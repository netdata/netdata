// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

// validUnit has the names that systemd accepts. Users run commands with them as root,
// and an account can give a name of its choice to some groups of processes.
var validUnit = regexp.MustCompile(`^[A-Za-z0-9:_.\\@][A-Za-z0-9:_.\\@-]{0,240}\.service$`)

// detailLastRun is for a JVM that has the agent from a load while it ran.
const detailLastRun = "Monitoring ends with the next restart of the application, " +
	"because Netdata has loaded the agent only into the running process. "

// detailUnverifiedOption is for such a JVM when the user has added the launch option
// since, but the helper has given no answer.
const detailUnverifiedOption = "The service has the launch option now, but Netdata does not know whether the next start " +
	"loads the agent. "

// launchInstructions tells how to add the launch option. Netdata never does that
// itself. An option for the unit reaches every java command of it, so a unit that also
// runs other applications gets none. A loaded JVM is monitored already and needs the
// option only before its next restart.
func launchInstructions(p jvm.Process, shared, loaded bool, option option) string {
	intro := "The application can load the agent when it starts."
	if loaded {
		intro = detailLastRun + "The application can load the agent with each start instead."
	}
	switch {
	case !validUnit.MatchString(p.Unit) || !validUnit.MatchString(p.RunningUnit):
		return paragraphs(intro, commandInstructions(loaded))
	case shared:
		return paragraphs(fmt.Sprintf("%s But %s also runs other Java programs, which might not start with the launch "+
			"option, so do not add it to the service.", intro, p.Unit), commandInstructions(loaded))
	case option == laterOption:
		return paragraphs(fmt.Sprintf("The service %s has the launch option, but this process started before. "+
			"Restart it to load the agent:", p.Unit), restartCommand(p))
	case option == lostOption:
		lost := fmt.Sprintf("The service %s has the launch option, but this process started without it. "+
			"Let systemd read the option again", p.Unit)
		if loaded {
			return paragraphs(detailLastRun+lost+":", "sudo systemctl daemon-reload",
				"The next start then loads the agent. But if sudo or su starts the application, the option does not "+
					"reach it. "+commandInstructions(true))
		}
		return paragraphs(lost+", and restart the process:",
			"sudo systemctl daemon-reload && "+restartCommand(p),
			"If this text stays, the option does not reach the application, for example because sudo or su starts it. "+
				commandInstructions(false))
	default:
		lines := []string{fmt.Sprintf("%s This command adds the launch option to %s:", intro, p.Unit), optionCommand(p.Unit)}
		if loaded {
			lines = append(lines, "The next start then loads the agent. The service need not restart now.")
		} else {
			lines = append(lines, restartAdvice(p), restartCommand(p))
		}
		return paragraphs(append(lines,
			"The option reaches every java command of the service, even those that are not running now, such as in "+
				"ExecStartPre=. "+wayBack("service")+" This command removes it:",
			removeCommand(p.Unit))...)
	}
}

// paragraphs keeps every command on a line of its own, so that users can copy it.
func paragraphs(lines ...string) string { return strings.Join(lines, "\n") }

// optionCommand returns one command for a shell. The name of the unit is only an
// argument of the script, so it cannot change what root runs.
func optionCommand(unit string) string {
	return fmt.Sprintf(`sudo sh -c 'umask 022; d=%s/$0.d; mkdir -p "$d" && `+
		`printf "%%s\n" "[Service]" "%s" > "$d/%s" && systemctl daemon-reload' %s`,
		unitDir, environmentLine(), optionFile, shellWord(unit))
}

// removeCommand includes the reload. Without it, systemd keeps the option, and a service
// that does not start with it still fails.
func removeCommand(unit string) string {
	return fmt.Sprintf("sudo rm %s && sudo systemctl daemon-reload",
		shellWord(fmt.Sprintf("%s/%s.d/%s", unitDir, unit, optionFile)))
}

func restartCommand(p jvm.Process) string {
	return "sudo systemctl restart " + shellWord(p.RunningUnit)
}

func restartAdvice(p jvm.Process) string {
	if p.Unit != p.RunningUnit {
		return "Then restart the instances of the service, one after the other if you like. This one restarts with:"
	}
	return "Then restart the service:"
}

// commandInstructions puts the option into one java command. Every program that the
// script or the application starts would inherit a variable. The option depends on the
// start file, because a removal deletes that one first and the launcher much later.
func commandInstructions(loaded bool) string {
	restart := ", and restart it:"
	if loaded {
		restart = ". The application need not restart now, but this text stays until it does:"
	}
	return paragraphs(
		"In the script that starts the application, add this to the java command in front of -jar"+restart,
		fmt.Sprintf("$(d=%s; [ -r $d/%s ] && echo -javaagent:$d/%s)", filepath.Dir(jvm.BundledStartFile()),
			filepath.Base(jvm.BundledStartFile()), filepath.Base(jvm.BundledLauncher())),
		"This works only in a shell script. If another program starts java directly, such as supervisord, "+
			"let it start a script instead. "+wayBack("application"))
}

// wayBack tells when to remove the option. Netdata cannot see every reason.
func wayBack(what string) string {
	return fmt.Sprintf("If the %s does not start then, remove the option and restart it. Also remove the option before you "+
		"change the Java runtime or hide %s from it.", what, filepath.Dir(jvm.BundledStartFile()))
}

// otherRefused explains why an application gets no instructions, although the
// examined JVM could have the option.
func otherRefused(pid int) string {
	return fmt.Sprintf("This JVM could start with the launch option, but Netdata has found a reason against it for the "+
		"process %d of the same application, and the option can reach both. The details of that process tell what to "+
		"change first.", pid)
}

func otherUnchecked(pid int) string {
	return fmt.Sprintf("This JVM could start with the launch option. Netdata also has to check the process %d of the same "+
		"application, because the option would reach both. It does so when a JVM has been running for 10 seconds. "+
		"If this text stays, find out why the application keeps starting new processes.", pid)
}

// shellWord quotes the only special character that a valid name of a unit can have.
// The word can also be a path with such a name.
func shellWord(word string) string {
	if strings.Contains(word, `\`) {
		return "'" + word + "'"
	}
	return word
}
