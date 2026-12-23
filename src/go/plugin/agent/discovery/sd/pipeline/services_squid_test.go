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

// The Squid master process starts the process that listens, and names it
// "(squid-1)", or "(squid-coord-4)" with three workers. Only a Squid without a
// master process (squid -N) listens as "squid".
func TestStockSquidRuleMatchesTheListeningProcess(t *testing.T) {
	want := []confgroup.Config{{
		"module": "squid", "name": "local", "url": "http://127.0.0.1:3128",
	}}

	tests := map[string]struct {
		port string
		comm string
		want []confgroup.Config
	}{
		"service":                {port: "3128", comm: "(squid-1)", want: want},
		"service with workers":   {port: "3128", comm: "(squid-coord-4)", want: want},
		"without master process": {port: "3128", comm: "squid", want: want},
		"another port":           {port: "8080", comm: "(squid-1)"},
		"another process":        {port: "3128", comm: "squidguard"},
	}

	bs, err := os.ReadFile("../../../../go.d/config/go.d/sd/net_listeners.conf")
	require.NoError(t, err)
	var cfg Config
	require.NoError(t, yaml.Unmarshal(bs, &cfg))
	svr, err := newServiceEngine(cfg.Services)
	require.NoError(t, err)

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			target := &squidListenerTarget{
				Port:    tc.port,
				Comm:    tc.comm,
				Address: "127.0.0.1:" + tc.port,
			}

			var got []confgroup.Config
			for _, c := range svr.compose(target) {
				if c.Module() == "squid" {
					got = append(got, c)
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

type squidListenerTarget struct {
	model.Base

	Address string
	Port    string
	Comm    string
	Cmdline string
}

func (t *squidListenerTarget) TUID() string { return "squid" }
func (t *squidListenerTarget) Hash() uint64 { return 1 }
