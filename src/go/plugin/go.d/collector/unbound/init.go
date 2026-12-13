// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/unbound/config"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

func (c *Collector) initConfig() (enabled bool) {
	if c.ConfPath == "" {
		c.Info("'conf_path' not set, skipping parameters auto detection")
		return true
	}

	// The file describes the unbound daemon on this host, so it must not override the settings of a job
	// that targets another server.
	if !c.isLocalAddress(c.Address) {
		c.Infof("'address' is not local to this host, not reading '%s' for parameters auto detection", c.ConfPath)
		return true
	}

	c.Infof("reading '%s'", c.ConfPath)
	cfg, err := config.Parse(c.ConfPath)
	if err != nil {
		c.Warningf("%v, skipping parameters auto detection", err)
		return true
	}

	if cfg.Empty() {
		c.Debug("empty configuration")
		return true
	}

	if enabled, ok := cfg.ControlEnabled(); ok && !enabled {
		c.Info("remote control is disabled in the configuration file")
		return false
	}

	c.applyConfig(cfg)
	return true
}

func (c *Collector) applyConfig(cfg *config.UnboundConfig) {
	c.Info("applying configuration")
	if cumulative, ok := cfg.Cumulative(); ok && cumulative != c.Cumulative {
		c.Debugf("changing 'cumulative_stats': %v => %v", c.Cumulative, cumulative)
		c.Cumulative = cumulative
	}
	if useCert, ok := cfg.ControlUseCert(); ok && useCert != c.UseTLS {
		c.Debugf("changing 'use_tls': %v => %v", c.UseTLS, useCert)
		c.UseTLS = useCert
	}
	if keyFile, ok := cfg.ControlKeyFile(); ok && keyFile != c.TLSKey {
		c.Debugf("changing 'tls_key': '%s' => '%s'", c.TLSKey, keyFile)
		c.TLSKey = keyFile
	}
	if certFile, ok := cfg.ControlCertFile(); ok && certFile != c.TLSCert {
		c.Debugf("changing 'tls_cert': '%s' => '%s'", c.TLSCert, certFile)
		c.TLSCert = certFile
	}
	if iface, ok := cfg.ControlInterface(); ok && adjustControlInterface(iface) != c.Address {
		address := adjustControlInterface(iface)
		c.Debugf("changing 'address': '%s' => '%s'", c.Address, address)
		c.Address = address
	}
	if port, ok := cfg.ControlPort(); ok && !socket.IsUnixSocket(c.Address) {
		if host, curPort, err := net.SplitHostPort(c.Address); err == nil && curPort != port {
			address := net.JoinHostPort(host, port)
			c.Debugf("changing 'address': '%s' => '%s'", c.Address, address)
			c.Address = address
		}
	}
}

func (c *Collector) initClient(ctx context.Context) (err error) {
	var tlsCfg *tls.Config
	useTLS := !socket.IsUnixSocket(c.Address) && c.UseTLS

	if useTLS && (c.TLSConfig.TLSCert == "" || c.TLSConfig.TLSKey == "") {
		return errors.New("'tls_cert' or 'tls_key' is missing")
	}

	if useTLS {
		if tlsCfg, err = tlscfg.NewTLSConfig(ctx, c.TLSConfig); err != nil {
			return err
		}
	}

	c.client = socket.New(socket.Config{
		Address: c.Address,
		Timeout: c.Timeout.Duration(),
		TLSConf: tlsCfg,
	})
	return nil
}

// isLocalAddress reports whether address, as written, names this host: a Unix socket, an empty host,
// "localhost", a loopback or unspecified IP, or an IP assigned to one of this host's network interfaces.
// Hostnames are not resolved, so any other name counts as remote.
func (c *Collector) isLocalAddress(address string) bool {
	if socket.IsUnixSocket(address) {
		return true
	}

	host := strings.TrimPrefix(strings.TrimPrefix(address, "tcp://"), "udp://")
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else {
		// No port: accept a bracketed IPv6 literal as written.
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

// isInterfaceIP reports whether ip is assigned to one of this host's network interfaces. An IPv6 zone is
// ignored: the interface address list does not say which interface holds an address.
func (c *Collector) isInterfaceIP(ip netip.Addr) bool {
	addrs, err := c.interfaceAddrs()
	if err != nil {
		c.Debugf("reading network interface addresses: %v, treating 'address' as remote", err)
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

func adjustControlInterface(value string) string {
	if socket.IsUnixSocket(value) {
		return value
	}
	if value == "0.0.0.0" {
		value = "127.0.0.1"
	}
	return net.JoinHostPort(value, "8953")
}
