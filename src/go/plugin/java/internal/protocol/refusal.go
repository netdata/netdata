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
// in the name of a thread. In the output, the word can have details.
const (
	refusedStack   = "stack"
	refusedOptions = "options"
	// The next ones are about the configuration of the JVM. Eligibility.java explains them.
	RefusedAgent      = "other"
	RefusedDebugger   = "debug"
	RefusedTelemetry  = "otel"
	RefusedManager    = "manager"
	RefusedClasses    = "classes"
	RefusedOption     = "flag"
	refusedJDK        = "jdk"
	refusedInstrument = "instrument"
	refusedArchive    = "archive"
	// RefusedAttach means that an option rules out a load into the running JVM.
	RefusedAttach = "attach"
	refusedBundle = "bundle"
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
	refusedStack: "The application is not an executable JAR file that a supported version of Spring Boot starts in the " +
		"usual way. The documentation of java.plugin lists the supported applications.",
	refusedOptions: "The application gets Java options from JDK_JAVA_OPTIONS, " +
		"which the launch option of Netdata uses, too. Put them into the command of the application, in front of -jar, and restart it.",
	refusedJDK: "Unsupported or unknown JVM version or vendor. " +
		"Run the application with Java 17, 21 or 25 of Eclipse Temurin or Amazon Corretto, or with Java 21 of Debian.",
	refusedInstrument: "The Java runtime has no module java.instrument, which every agent needs. " +
		"With the launch option, the application would not start. Add the module to the runtime and restart the application.",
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

// libraries has the names for users of the words about a library.
var libraries = map[string]string{
	"boot":   "Spring Boot",
	"mvc":    "Spring MVC",
	"tomcat": "Tomcat",
	"hikari": "HikariCP",
}

// configurations explains the words about the configuration of the JVM. A text has a
// place for the name of the cause and one for the variable that contains it. Without a
// name, the second text applies.
var configurations = map[string]struct{ named, unnamed string }{
	RefusedAgent: {
		named: "The application already has another agent, %s%s. Netdata does not add a second one. " +
			"To use the agent of Netdata instead, remove the other one and restart the application.",
		unnamed: "The application already has another agent%s. Netdata does not add a second one. " +
			"To use the agent of Netdata instead, remove the other one and restart the application.",
	},
	RefusedDebugger: {
		unnamed: "The application runs with a debugger (jdwp)%s. Netdata loads no agent into such a JVM. " +
			"Remove the option for the debugger and restart the application.",
	},
	RefusedTelemetry: {
		named: "The application has the OpenTelemetry setting %s%s, which would change what the agent of Netdata does. " +
			"Remove the setting and restart the application.",
		unnamed: "The application has a setting for OpenTelemetry%s, which would change what the agent of Netdata does. " +
			"Remove the setting and restart the application.",
	},
	RefusedManager: {
		unnamed: "The application has a security manager%s, which the agent does not support. " +
			"Remove the setting java.security.manager and restart the application.",
	},
	RefusedOption: {
		named: "The agent is not loaded into a JVM with the Java option %s%s. " +
			"If the application does not need the option, remove it and restart the application.",
		unnamed: "The agent is not loaded into a JVM with a Java option that Netdata does not know%s. " +
			"If the application does not need the option, remove it and restart the application.",
	},
	RefusedAttach: {
		named: "The application has the Java option %s%s, which disallows a load into the running JVM. " +
			"Set load to startup in the job to load the agent with the next start.",
		unnamed: "The application has Java options%s that disallow a load into the running JVM. " +
			"Set load to startup in the job to load the agent with the next start.",
	},
	refusedArchive: {
		named: "The application has the Java option %s%s, which creates a class data archive or requires one. " +
			"With the agent, the application might not start any more. Remove the option and restart the application.",
		unnamed: "The application creates a class data archive, or its Java options require one%s. " +
			"With the agent, it might not start any more. Remove these options and restart the application.",
	},
}

// LowestClassLimits are the lowest limits for the memory of classes in MiB that leave
// room for the agent. Eligibility.java has them, too.
var LowestClassLimits = map[string]uint64{
	"-XX:MaxMetaspaceSize":         256,
	"-XX:CompressedClassSpaceSize": 64,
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

// An application controls what the details of a word look like, so only these forms get
// into a text.
var (
	validName     = regexp.MustCompile(`^-{0,2}[A-Za-z0-9_][A-Za-z0-9._+:-]{0,63}$`)
	validVariable = regexp.MustCompile(`^(JAVA_TOOL_OPTIONS|_JAVA_OPTIONS|JDK_JAVA_OPTIONS)$`)
	validVersion  = regexp.MustCompile(`^[0-9][0-9A-Za-z._+-]{0,39}$`)
	validRelease  = regexp.MustCompile(`^([0-9]{1,6}\.[0-9]{1,6})\.[0-9]{1,6}$`)
	validLine     = regexp.MustCompile(`^[0-9]{1,6}\.[0-9]{1,6}$`)
)

// launcherRefusals are the reasons of the launcher, apart from those about memory.
var launcherRefusals = map[string]struct{}{
	refusedStack:     {},
	"boot":           {},
	"mvc":            {},
	"tomcat":         {},
	"hikari":         {},
	RefusedAgent:     {},
	RefusedDebugger:  {},
	RefusedTelemetry: {},
	RefusedManager:   {},
	RefusedClasses:   {},
	RefusedOption:    {},
	refusedOptions:   {},
	refusedJDK:       {},
	refusedBundle:    {},
	RefusedFailed:    {},
}

// IsLauncherRefusal reports whether the launcher leaves this word in a thread name.
func IsLauncherRefusal(word string) bool {
	_, ok := launcherRefusals[word]
	return ok || memoryDetail(word) != ""
}

// RefusalDetail explains an answer of a Java part: a word, then details with a space in
// front of each.
func RefusalDetail(answer string) string {
	fields := strings.Split(answer, " ")
	word, details := strings.ToLower(fields[0]), fields[1:]
	if detail, ok := refusals[word]; ok {
		return detail
	}
	if library, ok := libraries[word]; ok {
		return libraryDetail(library, details)
	}
	if _, ok := configurations[word]; ok || word == RefusedClasses {
		details = append(details, "", "")
		return ConfigurationDetail(word, details[0], details[1])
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

// libraryDetail explains why the version of a library is not supported.
func libraryDetail(library string, details []string) string {
	const boot = "Spring Boot"
	switch {
	case len(details) == 1 && details[0] == "none":
		return fmt.Sprintf("The application has no %s. "+
			"Netdata supports Spring Boot applications with Spring MVC, Tomcat and HikariCP.", library)
	case len(details) == 1 && details[0] == "several":
		return fmt.Sprintf("The application contains more than one version of %s. "+
			"Netdata supports only applications with one.", library)
	case len(details) == 2 && validVersion.MatchString(details[0]) && validRelease.MatchString(details[1]):
		var context string
		if library != boot {
			context = " with this version of Spring Boot"
		}
		line := validRelease.FindStringSubmatch(details[1])[1]
		return fmt.Sprintf("%s %s is not supported%s. Netdata supports %s and later %s releases.",
			library, details[0], context, details[1], line)
	case len(details) == 3 && validVersion.MatchString(details[0]) &&
		validLine.MatchString(details[1]) && validLine.MatchString(details[2]):
		return fmt.Sprintf("%s %s is not supported. Netdata supports the versions from %s to %s "+
			"that the documentation of java.plugin lists.", library, details[0], details[1], details[2])
	default:
		return fmt.Sprintf("The application has no supported version of %s. "+
			"The documentation of java.plugin lists the supported versions.", library)
	}
}

// ConfigurationDetail explains a word about the configuration of the JVM. It names the
// cause, and the variable that contains it, if both have the usual form.
func ConfigurationDetail(word, name, variable string) string {
	var from string
	if validVariable.MatchString(variable) {
		from = ", set in " + variable
	}
	if word == RefusedClasses {
		return classesDetail(name, from)
	}
	text := configurations[word]
	if text.named == "" || !validName.MatchString(name) {
		return fmt.Sprintf(text.unnamed, from)
	}
	return fmt.Sprintf(text.named, name, from)
}

// classesDetail tells the lowest limit. Without a known option, it covers both.
func classesDetail(name, from string) string {
	const reason = "The agent needs some of it, too, so the application could run out of it and end. "
	if lowest, ok := LowestClassLimits[name]; ok {
		return fmt.Sprintf("The application limits the memory for its classes with the Java option %s%s. "+reason+
			"Set the option to at least %dm, or remove it, and restart the application.", name, from, lowest)
	}
	return fmt.Sprintf("The application limits the memory for its classes%s. "+reason+
		"Set -XX:MaxMetaspaceSize to at least %dm and -XX:CompressedClassSpaceSize to at least %dm, or remove them, "+
		"and restart the application.",
		from, LowestClassLimits["-XX:MaxMetaspaceSize"], LowestClassLimits["-XX:CompressedClassSpaceSize"])
}
