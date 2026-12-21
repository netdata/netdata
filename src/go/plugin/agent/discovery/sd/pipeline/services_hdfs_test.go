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

// HDFS daemons run as `java`. The Hadoop launch scripts name the daemon in the
// first argument after the binary (-Dproc_<daemon>), so it stays within the
// command-line size limit of local-listeners, unlike the class name at the end.
func TestStockHDFSRulesMatchTheDaemonOnItsWebPort(t *testing.T) {
	const java = "/usr/lib/jvm/java-11-openjdk-amd64/bin/java"
	const opts = " -Djava.net.preferIPv4Stack=true -Dhadoop.security.logger=INFO,RFAS"
	const namenode = java + " -Dproc_namenode" + opts + " org.apache.hadoop.hdfs.server.namenode.NameNode"

	tests := map[string]struct {
		port    string
		cmdline string
		want    []confgroup.Config
	}{
		"NameNode web port": {
			port:    "9870",
			cmdline: namenode,
			want: []confgroup.Config{{
				"module": "hdfs", "name": "namenode_local", "url": "http://127.0.0.1:9870/jmx",
			}},
		},
		"DataNode web port": {
			port:    "9864",
			cmdline: java + " -Dproc_datanode" + opts + " org.apache.hadoop.hdfs.server.datanode.DataNode",
			want: []confgroup.Config{{
				"module": "hdfs", "name": "datanode_local", "url": "http://127.0.0.1:9864/jmx",
			}},
		},
		"NameNode RPC port": {
			port:    "8020",
			cmdline: namenode,
		},
		"SecondaryNameNode web port": {
			port:    "9868",
			cmdline: java + " -Dproc_secondarynamenode" + opts + " org.apache.hadoop.hdfs.server.namenode.SecondaryNameNode",
		},
		"other Java service on the NameNode port": {
			port:    "9870",
			cmdline: java + " -jar /opt/app/app.jar",
		},
	}

	bs, err := os.ReadFile("../../../../go.d/config/go.d/sd/net_listeners.conf")
	require.NoError(t, err)
	var cfg Config
	require.NoError(t, yaml.Unmarshal(bs, &cfg))
	svr, err := newServiceEngine(cfg.Services)
	require.NoError(t, err)

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			target := &hdfsListenerTarget{
				Port:    tc.port,
				Comm:    "java",
				Cmdline: tc.cmdline,
				Address: "127.0.0.1:" + tc.port,
			}

			var got []confgroup.Config
			for _, c := range svr.compose(target) {
				if c.Module() == "hdfs" {
					got = append(got, c)
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

type hdfsListenerTarget struct {
	model.Base

	Address string
	Port    string
	Comm    string
	Cmdline string
}

func (t *hdfsListenerTarget) TUID() string { return "hdfs" }
func (t *hdfsListenerTarget) Hash() uint64 { return 1 }
