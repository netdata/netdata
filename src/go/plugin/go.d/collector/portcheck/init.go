// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) initPorts() {
	meter := c.store.Write().SnapshotMeter("")

	for _, port := range uniquePorts(c.Ports) {
		c.tcpPorts = append(c.tcpPorts, &tcpPort{
			address: c.portAddress(port),
			metrics: newTCPMetrics(c.portMeter(meter, port)),
		})
	}

	for _, port := range uniquePorts(c.UDPPorts) {
		c.udpPorts = append(c.udpPorts, &udpPort{
			address: c.portAddress(port),
			metrics: newUDPMetrics(c.portMeter(meter, port)),
		})
	}
}

// uniquePorts drops repeated ports: the form rejects them, but a configuration file can have them.
func uniquePorts(ports []int) []int {
	return slices.Compact(slices.Sorted(slices.Values(ports)))
}

func (c *Collector) portAddress(port int) string {
	// JoinHostPort adds the brackets of an IPv6 address, which the configured host can already have.
	return net.JoinHostPort(strings.Trim(c.Host, "[]"), strconv.Itoa(port))
}

func (c *Collector) portMeter(meter metrix.SnapshotMeter, port int) metrix.SnapshotMeter {
	return meter.WithLabels(
		metrix.Label{
			Key:   "host",
			Value: c.Host,
		},
		metrix.Label{
			Key:   "port",
			Value: strconv.Itoa(port),
		},
	)
}
