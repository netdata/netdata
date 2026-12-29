// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLaunchInstructions(t *testing.T) {
	const directory = "/usr/share/netdata/java"
	const script = "if [ -r " + directory + "/netdata-java-start.jar ]; " +
		"then export JDK_JAVA_OPTIONS=-javaagent:" + directory + "/netdata-java-start.jar; fi"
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
		assert.Contains(t, got, script)
		assert.Contains(t, got, "If the application does not start then, remove the line.")
		assert.NotContains(t, got, "systemctl")
		if shared {
			assert.Contains(t, got, unit+" also runs other Java programs")
		}
	}
}
