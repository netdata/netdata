// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLaunchInstructions(t *testing.T) {
	const directory = "/usr/share/netdata/java"
	for unit, want := range map[string]string{
		"orders.service":       "Run systemctl edit orders.service, add ",
		"orders@.service":      "Run systemctl edit orders@.service, add ",
		`my\x2dorders.service`: `Run systemctl edit 'my\x2dorders.service', add `,
	} {
		got := launchInstructions(unit)
		assert.Contains(t, got, want)
		assert.Contains(t, got, "[Service] and EnvironmentFile=-"+directory+"/start.env,")
		assert.NotContains(t, got, "JDK_JAVA_OPTIONS")
	}
	script := launchInstructions("")
	assert.Contains(t, script, "if [ -r "+directory+"/netdata-java-start.jar ]; "+
		"then export JDK_JAVA_OPTIONS=-javaagent:"+directory+"/netdata-java-start.jar; fi")
	assert.NotContains(t, script, "systemctl")
}
