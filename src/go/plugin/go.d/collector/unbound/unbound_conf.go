// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/unbound/config"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

const defaultControlPort = "8953"

// useUnboundConf replaces the connection settings of the job with the ones in unbound.conf. The file describes the
// Unbound server on this host, so a job with another target ignores it.
func (c *Collector) useUnboundConf() error {
	if c.ConfPath == "" {
		return nil
	}
	if !c.isLocalAddress(c.Address) {
		c.Infof("not reading '%s': the address is not on this host", c.ConfPath)
		return nil
	}

	conf, err := config.Parse(c.ConfPath)
	if err != nil {
		c.Warningf("not using the settings of the Unbound configuration file: %v", err)
		return nil
	}
	if enabled, ok := conf.ControlEnabled(); ok && !enabled {
		return fmt.Errorf("remote control is disabled in '%s'", c.ConfPath)
	}

	c.Infof("using the remote control settings of '%s'", c.ConfPath)
	c.applyUnboundConf(conf)

	return nil
}

func (c *Collector) applyUnboundConf(conf *config.UnboundConfig) {
	if cumulative, ok := conf.Cumulative(); ok {
		c.Cumulative = cumulative
	}
	if useTLS, ok := conf.ControlUseCert(); ok {
		c.UseTLS = useTLS
	}
	if keyFile, ok := conf.ControlKeyFile(); ok {
		c.TLSKey = keyFile
	}
	if certFile, ok := conf.ControlCertFile(); ok {
		c.TLSCert = certFile
	}
	if iface, ok := conf.ControlInterface(); ok {
		c.Address = controlAddress(iface)
	}
	if port, ok := conf.ControlPort(); ok && !socket.IsUnixSocket(c.Address) {
		if host, _, err := net.SplitHostPort(c.Address); err == nil {
			c.Address = net.JoinHostPort(host, port)
		}
	}
}

// controlAddress returns the address to connect to for a control-interface value.
func controlAddress(iface string) string {
	if socket.IsUnixSocket(iface) {
		return iface
	}
	if iface == "0.0.0.0" {
		iface = "127.0.0.1"
	}
	return net.JoinHostPort(iface, defaultControlPort)
}

// isLocalAddress reports whether address, as written, names this host: a Unix socket, an empty host, "localhost", a
// loopback or unspecified IP, or the IP of a network interface. It does not resolve other names, which count as remote.
func (c *Collector) isLocalAddress(address string) bool {
	if socket.IsUnixSocket(address) {
		return true
	}

	host := strings.TrimPrefix(strings.TrimPrefix(address, "tcp://"), "udp://")
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else {
		// No port. An IPv6 address can still have brackets.
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}

	if host == "" || strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return ip.IsLoopback() || ip.IsUnspecified() || c.isInterfaceIP(ip)
}

// isInterfaceIP ignores the zone of an IPv6 address: the list of interface addresses has no zones.
func (c *Collector) isInterfaceIP(ip netip.Addr) bool {
	addrs, err := c.interfaceAddrs()
	if err != nil {
		c.Debugf("cannot list the network interface addresses: %v", err)
		return false
	}

	ip = ip.WithZone("").Unmap()
	for _, addr := range addrs {
		var ifaceIP net.IP
		switch v := addr.(type) {
		case *net.IPNet:
			ifaceIP = v.IP
		case *net.IPAddr:
			ifaceIP = v.IP
		}
		if a, ok := netip.AddrFromSlice(ifaceIP); ok && a.Unmap() == ip {
			return true
		}
	}
	return false
}
