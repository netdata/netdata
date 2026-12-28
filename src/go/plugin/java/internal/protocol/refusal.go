// SPDX-License-Identifier: GPL-3.0-or-later

package protocol

import (
	"path/filepath"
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
	refusedMemory     = "memory"
	refusedBundle     = "bundle"
	// RefusedHidden means that the application cannot read the bundle. The helper
	// finds that itself.
	RefusedHidden = "hidden"
	// refusedPresent means that the launch option has had no effect.
	refusedPresent = "present"
	// RefusedFailed means that the agent did not start. It can have left something in
	// the JVM, unlike every other reason.
	RefusedFailed = "failed"
)

// refusals explains each reason and what to do about it.
var refusals = map[string]string{
	refusedStack: "Unsupported Spring Boot, Tomcat or HikariCP application. " +
		"The documentation of java.plugin lists the supported versions.",
	RefusedConfig: "Existing instrumentation or conflicting telemetry configuration. " +
		"Remove other Java agents, OpenTelemetry settings, a security manager, JAVA_TOOL_OPTIONS and _JAVA_OPTIONS, " +
		"then restart the application.",
	refusedOptions: "The application gets Java options from JDK_JAVA_OPTIONS, " +
		"which the launch option of Netdata uses, too. Put them into the command of the application, in front of -jar, and restart it.",
	refusedJDK: "Unsupported JVM version or vendor. " +
		"Run the application with Java 17, 21 or 25 of Eclipse Temurin or Amazon Corretto.",
	refusedInstrument: "The Java runtime has no module java.instrument, " +
		"so the application would not start with the launch option. Add the module to the runtime and restart the application.",
	refusedArchive: "The application creates a class data archive, or its Java options require one. " +
		"With the agent, it might not start any more. Remove these options and restart the application.",
	refusedMemory: "The agent needs 96 MiB of free memory beside the maximum heap, " +
		"and the application started with less or with unreadable limits. Raise the memory limit or lower the maximum heap, then restart the application.",
	refusedBundle: "The files of java.plugin did not match when the application started, for example during an update. " +
		"Restart the application.",
	RefusedHidden: "The application cannot read the files in " + filepath.Join(buildinfo.StockDataDir, "java") + ", " +
		"so it might not start with the launch option. " +
		"In a systemd service, options such as InaccessiblePaths= and TemporaryFileSystem= hide them. " +
		"Allow the access and restart the application.",
	refusedPresent: "The application has the launch option of Netdata, but no agent. Restart the application. " +
		"If this repeats, remove the launch option.",
	RefusedFailed: "The agent did not start. Restart the application. If this repeats, remove the launch option.",
}

// launcherRefusals are the reasons of the launcher.
var launcherRefusals = map[string]struct{}{
	refusedStack:   {},
	RefusedConfig:  {},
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
	return "Netdata could not examine the JVM, for example because the application has Linux capabilities. " +
		"Remove them, such as AmbientCapabilities= in a systemd service, and restart the application."
}
