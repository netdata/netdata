// SPDX-License-Identifier: GPL-3.0-or-later

package pipeline

import (
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/sd/model"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

// ActiveMQ Classic runs as `java`. All its launchers set the activemq.home property. ActiveMQ Artemis uses the same
// port, and its command line also contains `activemq`, but it does not have the pages that the collector reads.
func TestStockActiveMQRuleMatchesTheWebConsoleOfClassic(t *testing.T) {
	const classic = "/usr/bin/java -Xms64M -Xmx1G -Djava.security.auth.login.config=/opt/activemq/conf/login.config " +
		"-Dactivemq.classpath=/opt/activemq/conf: -Dactivemq.home=/opt/activemq -Dactivemq.base=/opt/activemq " +
		"-jar /opt/activemq/bin/activemq.jar start"

	tests := map[string]struct {
		port    string
		cmdline string
		want    []confgroup.Config
	}{
		"Classic on the Web Console port": {
			port:    "8161",
			cmdline: classic,
			want: []confgroup.Config{{
				"module": "activemq", "name": "local", "url": "http://127.0.0.1:8161", "webadmin": "admin",
			}},
		},
		"Classic on the OpenWire port": {
			port:    "61616",
			cmdline: classic,
		},
		"Artemis on the same port": {
			port: "8161",
			cmdline: "/usr/bin/java -classpath /opt/activemq-artemis/lib/artemis-boot.jar " +
				"-Dartemis.home=/opt/activemq-artemis org.apache.activemq.artemis.boot.Artemis run",
		},
		"other Java service on the same port": {
			port:    "8161",
			cmdline: "/usr/bin/java -jar /opt/app/app.jar",
		},
	}

	bs, err := os.ReadFile("../../../../go.d/config/go.d/sd/net_listeners.conf")
	require.NoError(t, err)
	var cfg Config
	require.NoError(t, yaml.Unmarshal(bs, &cfg))
	svr, err := newServiceEngine(cfg.Services)
	require.NoError(t, err)

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, svr.compose(&activemqListenerTarget{
				Port:    test.port,
				Comm:    "java",
				Cmdline: test.cmdline,
				Address: "127.0.0.1:" + test.port,
			}))
		})
	}
}

type activemqListenerTarget struct {
	model.Base

	Address string
	Port    string
	Comm    string
	Cmdline string
}

func (t *activemqListenerTarget) TUID() string { return "activemq" }
func (t *activemqListenerTarget) Hash() uint64 { return 1 }
