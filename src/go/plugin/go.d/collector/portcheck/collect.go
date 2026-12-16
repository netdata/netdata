// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

func (c *Collector) checkPorts(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	var wg sync.WaitGroup
	for _, port := range c.tcpPorts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.checkTCPPort(port)
		}()
	}
	if c.doUDPPorts {
		for _, port := range c.udpPorts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c.checkUDPPort(port)
			}()
		}
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}

	hasData := len(c.tcpPorts) > 0
	for _, port := range c.udpPorts {
		port.measured = c.doUDPPorts && port.err == nil
		if port.measured {
			port.seen = true
			hasData = true
			continue
		}
		if !c.doUDPPorts {
			continue
		}
		// Stop accepting results in configuration order, including for the rest of this batch.
		if isListenOpNotPermittedError(port.err) {
			c.doUDPPorts = false
			c.Warningf("disabling UDP checks for %s: %v", c.Host, port.err)
			continue
		}
		c.Limit("portcheck:udp", 1, time.Hour).Warningf("UDP port check failed for '%s': %v", c.address(port.number), port.err)
	}
	if !hasData {
		return errors.New("no metrics collected")
	}
	return nil
}

func (c *Collector) address(port int) string {
	// net.JoinHostPort expects literal IPv6 address, it adds []
	host := strings.Trim(c.Host, "[]")
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func durationToMs(duration time.Duration) int {
	return int(duration) / (int(time.Millisecond) / int(time.Nanosecond))
}

func isListenOpNotPermittedError(err error) bool {
	// icmp.ListenPacket failed (socket: operation not permitted)
	var opErr *net.OpError
	return errors.As(err, &opErr) &&
		opErr.Op == "listen" &&
		strings.Contains(opErr.Error(), "operation not permitted")
}
