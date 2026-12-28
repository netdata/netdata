// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

// launchInstructions tells how to add the launch option. Netdata never does that
// itself. The unit is empty outside a systemd service.
func launchInstructions(unit string) string {
	if unit == "" {
		return fmt.Sprintf("The application can load the agent when it starts. "+
			"Add this line to the script that starts it, in front of the java command, and restart it: "+
			"if [ -r %[1]s ]; then export JDK_JAVA_OPTIONS=-javaagent:%[1]s; fi", jvm.BundledLauncher())
	}
	return fmt.Sprintf("The application can load the agent when it starts. "+
		"Run systemctl edit %s, add the two lines [Service] and EnvironmentFile=-%s, and restart the service. "+
		"Remove them before you change the Java runtime of the service or hide %s from it, "+
		"because the application might not start then.",
		shellWord(unit), jvm.BundledStartFile(), filepath.Dir(jvm.BundledStartFile()))
}

// shellWord quotes the only special character that the name of a unit can have.
func shellWord(unit string) string {
	if strings.Contains(unit, `\`) {
		return "'" + unit + "'"
	}
	return unit
}
