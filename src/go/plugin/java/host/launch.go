// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

// launchInstructions tells how to add the launch option. Netdata never does that
// itself. The unit is empty outside a systemd service. The option reaches every java
// command of a unit, so a unit that also runs other applications does not get it.
func launchInstructions(unit string, shared bool) string {
	const intro = "The application can load the agent when it starts. "
	switch {
	case unit == "":
		return intro + "Add this line to the script that starts it, in front of the java command, and restart it: " +
			scriptLine() + " " + wayBack("application", "line")
	case shared:
		return intro + fmt.Sprintf("But %s also runs other Java programs, which might not start with the launch option, "+
			"so do not add it to the service. Add this line to a script that starts only this application, "+
			"in front of the java command, and restart it: %s %s", unit, scriptLine(), wayBack("application", "line"))
	default:
		return intro + fmt.Sprintf("Run systemctl edit %s, add the two lines [Service] and EnvironmentFile=-%s, "+
			"and restart the service. The lines reach every java command of the service, "+
			"also those that do not run now, such as in ExecStartPre=. %s "+
			"If this text comes again after the restart, the lines do not reach the application, "+
			"for example because sudo starts it. Then add the option to its start script, "+
			"as the documentation of java.plugin describes.",
			shellWord(unit), jvm.BundledStartFile(), wayBack("service", "lines"))
	}
}

// scriptLine sets the option only while the launcher exists.
func scriptLine() string {
	return fmt.Sprintf("if [ -r %[1]s ]; then export JDK_JAVA_OPTIONS=-javaagent:%[1]s; fi", jvm.BundledLauncher())
}

// wayBack tells when to remove the option. Netdata cannot see every reason.
func wayBack(what, lines string) string {
	return fmt.Sprintf("If the %[1]s does not start then, remove the %[2]s. Also remove the %[2]s before you change its "+
		"Java runtime or hide %[3]s from it.", what, lines, filepath.Dir(jvm.BundledStartFile()))
}

// otherRefused explains why an application gets no instructions, although the
// examined JVM could have the option.
func otherRefused(pid int) string {
	return fmt.Sprintf("This JVM could start with the launch option, but the process %d of the same application might not, "+
		"and the option can reach both. The details of that process tell what to change first.", pid)
}

func otherLoaded(pid int) string {
	return fmt.Sprintf("This JVM could start with the launch option. The process %d of the same application has the agent "+
		"already, so Netdata cannot check it, and the option can reach both. Restart that process first.", pid)
}

// shellWord quotes the only special character that the name of a unit can have.
func shellWord(unit string) string {
	if strings.Contains(unit, `\`) {
		return "'" + unit + "'"
	}
	return unit
}
