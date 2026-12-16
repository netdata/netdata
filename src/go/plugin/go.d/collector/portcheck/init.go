// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"errors"
	"net"
	"strconv"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type dialTCPFunc func(network, address string, timeout time.Duration) (net.Conn, error)

func (c *Collector) validateConfig() error {
	if c.Host == "" {
		return errors.New("missing required parameter: 'host' must be specified")
	}
	if len(c.Ports) == 0 && len(c.UDPPorts) == 0 {
		return errors.New("missing required parameters: at least one of 'ports' (TCP) or 'udp_ports' (UDP) must be specified")
	}
	return nil
}

func (c *Collector) initPorts() (tcpPorts []*tcpPort, udpPorts []*udpPort) {
	meter := c.store.Write().SnapshotMeter("")
	portMeter := func(port int) metrix.SnapshotMeter {
		return meter.WithLabels(
			metrix.Label{Key: "host", Value: c.Host},
			metrix.Label{Key: "port", Value: strconv.Itoa(port)},
		)
	}

	for _, port := range c.Ports {
		tcpPorts = append(tcpPorts, &tcpPort{
			number:  port,
			metrics: newTCPMetrics(portMeter(port)),
		})
	}
	for _, port := range c.UDPPorts {
		udpPorts = append(udpPorts, &udpPort{
			number:  port,
			metrics: newUDPMetrics(portMeter(port)),
		})
	}
	return tcpPorts, udpPorts
}
