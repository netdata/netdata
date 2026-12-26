// SPDX-License-Identifier: GPL-3.0-or-later

package privileged

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIdentityParsers(t *testing.T) {
	stat := "42 (name with ) inside) S " + strings.Repeat("0 ", 18) + "12345 0"
	start, err := startTime(stat)
	require.NoError(t, err)
	require.EqualValues(t, 12345, start)
	_, err = startTime("42 broken")
	require.Error(t, err)
	uid, gid, err := credentials("Uid:\t1001\t1001\t1001\t1001\nGid:\t1002\t1002\t1002\t1002\n")
	require.NoError(t, err)
	require.EqualValues(t, 1001, uid)
	require.EqualValues(t, 1002, gid)
	for _, status := range []string{"Uid: 0 1001 0 1001\nGid: 1 1 1 1", "Uid: 1 1 1 1", "Uid: 1 1 1 1\nGid: 1 2 1 1"} {
		_, _, err = credentials(status)
		require.Error(t, err)
	}
}

func TestApplication(t *testing.T) {
	for name, tt := range map[string]struct {
		args []string
		want string
	}{
		"jar basename":      {[]string{"java", "-jar", "/private/orders.jar", "--password=hidden"}, "orders.jar"},
		"application flags": {[]string{"java", "-Xmx128m", "-Dservice.name=ignored", "-jar", "/x/pay ment.jar", "--spring.application.name=ignored"}, "pay_ment.jar"},
		"class path":        {[]string{"java", "-cp", "/x", "org.example.Main", "-jar", "fake.jar"}, ""},
		"module":            {[]string{"java", "--module", "service", "-jar", "fake.jar"}, ""},
		"argfile":           {[]string{"java", "@options", "-jar", "orders.jar"}, ""},
		"disabled":          {[]string{"java", "-XX:+DisableAttachMechanism", "-jar", "orders.jar"}, ""},
		"loading denied":    {[]string{"java", "-XX:-EnableDynamicAgentLoading", "-jar", "orders.jar"}, ""},
		"existing agent":    {[]string{"java", "-javaagent:custom.jar", "-jar", "orders.jar"}, ""},
		"existing SDK":      {[]string{"java", "-Dotel.service.name=other", "-jar", "orders.jar"}, ""},
		"malformed":         {[]string{"java", "-jar"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, reason := application([]byte(strings.Join(tt.args, "\x00") + "\x00"))
			if tt.want == "" {
				require.NotEmpty(t, reason)
				require.Equal(t, "java", got)
				return
			}
			require.Empty(t, reason)
			require.Equal(t, tt.want, got)
		})
	}
	_, reason := application([]byte("java\x00-jar\x00app.jar"))
	require.NotEmpty(t, reason)
	require.Len(t, displayName(strings.Repeat("a", 200)), 128)
}
