// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLaunchInstructions(t *testing.T) {
	const directory = "/usr/share/netdata/java"
	const option = "$(d=" + directory + "; [ -r $d/start.env ] && echo -javaagent:$d/netdata-java-start.jar) "
	for unit, want := range map[string]string{
		"orders.service":       "Run systemctl edit orders.service, add ",
		"orders@.service":      "Run systemctl edit orders@.service, add ",
		`my\x2dorders.service`: `Run systemctl edit 'my\x2dorders.service', add `,
	} {
		got := launchInstructions(unit, false)
		assert.Contains(t, got, want)
		assert.Contains(t, got, "[Service] and EnvironmentFile=-"+directory+"/start.env,")
		assert.Contains(t, got, "If the service does not start then, remove the lines.")
		assert.NotContains(t, got, "JDK_JAVA_OPTIONS")
	}
	for unit, shared := range map[string]bool{"": false, "supervisor.service": true} {
		got := launchInstructions(unit, shared)
		assert.Contains(t, got, "in front of -jar, and restart it: "+option)
		assert.Contains(t, got, "This works only in a shell script.")
		assert.Contains(t, got, "If the application does not start then, remove the option.")
		assert.NotContains(t, got, "systemctl")
		assert.NotContains(t, got, "JDK_JAVA_OPTIONS", "other programs would inherit a variable")
		if shared {
			assert.Contains(t, got, unit+" also runs other Java programs")
		}
	}
}
