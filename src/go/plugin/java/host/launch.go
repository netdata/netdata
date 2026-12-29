// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

// launchInstructions tells how to add the launch option. Netdata never does that
// itself. The unit is empty outside a systemd service. The lines for a unit reach
// every java command of it, so a unit that also runs other applications gets none.
func launchInstructions(unit string, shared bool) string {
	const intro = "The application can load the agent when it starts. "
	switch {
	case unit == "":
		return intro + commandInstructions()
	case shared:
		return intro + fmt.Sprintf("But %s also runs other Java programs, which might not start with the launch option, "+
			"so do not add it to the service. ", unit) + commandInstructions()
	default:
		return intro + fmt.Sprintf("Run systemctl edit %s, add the two lines [Service] and EnvironmentFile=-%s, "+
			"and restart the service. The lines reach every java command of the service, "+
			"even those that are not running now, such as in ExecStartPre=. %s "+
			"If this text comes again after the restart, the lines do not reach the application, "+
			"for example because sudo starts it. Then add the option to its java command, "+
			"as the documentation of java.plugin describes.",
			shellWord(unit), jvm.BundledStartFile(), wayBack("service", "lines"))
	}
}

// commandInstructions puts the option into one java command. Every program that the
// script or the application starts would inherit a variable. The option depends on the
// start file, because a removal deletes that one first and the launcher much later.
func commandInstructions() string {
	return fmt.Sprintf("In the script that starts it, add this to the java command in front of -jar, and restart it: "+
		"$(d=%s; [ -r $d/%s ] && echo -javaagent:$d/%s) "+
		"This works only in a shell script. If another program starts java directly, such as supervisord, "+
		"let it start a script instead. %s", filepath.Dir(jvm.BundledStartFile()), filepath.Base(jvm.BundledStartFile()),
		filepath.Base(jvm.BundledLauncher()), wayBack("application", "option"))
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

func otherUnchecked(pid int) string {
	return fmt.Sprintf("This JVM could start with the launch option. Netdata also has to check the process %d of the same "+
		"application, because the option would reach both. It does so when a JVM has been running for 10 seconds. "+
		"If this text stays, find out why the application keeps starting new processes.", pid)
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
