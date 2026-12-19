// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dnsmasq_dhcp

func (c *Collector) checkLeasesFile() error {
	f, err := openRegularFile(c.LeasesPath)
	if err != nil {
		return err
	}
	_ = f.Close()
	return nil
}
