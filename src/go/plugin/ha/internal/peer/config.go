// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/memberlist"

	"github.com/netdata/netdata/go/plugins/logger"
)

// KeySize is the size of the group key: AES-256.
const KeySize = 32

// Timing derived from the failure timeout, for a group of n configured members (see probeInterval):
//
//   - memberlist probes one other member per probe interval, in rounds over a shuffled list, so after a member falls
//     silent this member starts probing it within probeWait(n) probe intervals;
//   - the probe fails within one more probe interval (direct ping, then indirect pings, until the interval ends);
//   - the suspicion then lasts suspicionMult x max(1, log10 n) probe intervals, with no extension (the maximum
//     suspicion multiplier is 1) and no slowdown of a degraded member (the maximum awareness multiplier is 1).
//
// The probe interval is the failure timeout divided by the sum, so this member declares a silent member failed within
// the failure timeout for every group size. The probe timeout is half the probe interval.
const (
	suspicionMult     = 4
	maxGossipInterval = 200 * time.Millisecond
	pushPullInterval  = 30 * time.Second
	// gossipToTheDeadTime is how long memberlist keeps a dead node; a departed member stays in the view as long.
	gossipToTheDeadTime = pushPullInterval
	leaveTimeout        = time.Second
	labelPrefix         = "netdata-ha:"
	logLimitWindow      = time.Minute
)

// Config configures the membership of one member in one group.
type Config struct {
	// Group is the group name. It is the memberlist label, authenticated with the key, so traffic of another group
	// is discarded.
	Group string
	// ID is this member's ID, its memberlist node name.
	ID string
	// Name is this member's host name, for display.
	Name string
	// Listen is the address of the group's listener: an IP literal and a port.
	Listen string
	// Advertise, when set, is the address peers use to reach this member: an IP literal and a port.
	Advertise string
	// Peers are the members to join and rejoin, as host or host:port; the port defaults to the Listen port.
	Peers []string
	// Key is the group key, KeySize bytes.
	Key []byte
	// FailureTimeout bounds the time this member takes to declare a silent member failed.
	FailureTimeout time.Duration
	// Logger receives memberlist's messages, rate limited.
	Logger *logger.Logger
	// NewTransport, when set, creates the transport instead of binding Listen. Tests use it to inject faults.
	NewTransport func() (memberlist.NodeAwareTransport, error)

	// forgetAfter, when set, replaces how long a departed member stays in the view; tests shorten it.
	forgetAfter time.Duration
	// lookup, when set, resolves peer entries instead of DNS; tests use it to name peers.
	lookup func(ctx context.Context, hostPort string, timeout time.Duration) ([]string, error)
}

// Validate checks the configuration without touching the network.
func (c Config) Validate() error {
	if err := checkID(c.ID); err != nil {
		return fmt.Errorf("member ID: %w", err)
	}
	if len(labelPrefix+c.Group) > memberlist.LabelMaxSize {
		return errors.New("group name is too long for the peer label")
	}
	if _, _, err := splitIPPort(c.Listen); err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	if c.Advertise != "" {
		if _, _, err := splitIPPort(c.Advertise); err != nil {
			return fmt.Errorf("advertise: %w", err)
		}
	}
	for _, p := range c.Peers {
		if _, err := c.peerAddress(p); err != nil {
			return fmt.Errorf("peer %q: %w", p, err)
		}
	}
	if len(c.Key) != KeySize {
		return fmt.Errorf("key must be %d bytes", KeySize)
	}
	if c.FailureTimeout <= 0 {
		return errors.New("failure timeout must be positive")
	}
	return nil
}

// probeInterval is the memberlist probe interval the configuration maps to.
func (c Config) probeInterval() time.Duration {
	n := max(len(c.Peers)+1, 2)
	intervals := float64(probeWait(n)+1) + suspicionMult*max(1, math.Log10(float64(n)))
	return time.Duration(float64(c.FailureTimeout) / intervals)
}

// probeWait is the longest time, in probe intervals, between two probes of one member in a group of n members.
// memberlist probes one other member per interval in rounds over a shuffled list, so a member probed first in one
// round and last in the next waits 2n-3 intervals. A probe attempt also gives up after n checks, counting the
// reshuffle at the end of a round and every skip of this member's own entry. In a group of two, the reshuffle and one
// skip use them all, and in a group of three the reshuffle and a skip on each side of it, so that interval probes
// nobody.
func probeWait(n int) int {
	if n <= 3 {
		return 2*n - 2
	}
	return 2*n - 3
}

// peerAddress returns a peer entry as host:port, with the Listen port when the entry has none.
func (c Config) peerAddress(p string) (string, error) {
	if p == "" {
		return "", errors.New("empty address")
	}
	host, port, err := net.SplitHostPort(p)
	if err != nil {
		// No port, or an IPv6 literal without brackets.
		host, port = p, ""
		if ip := net.ParseIP(p); ip == nil && strings.Contains(p, ":") {
			return "", err
		}
	}
	if host == "" {
		return "", errors.New("empty host")
	}
	if port == "" {
		_, listenPort, err := splitIPPort(c.Listen)
		if err != nil {
			return "", err
		}
		port = strconv.Itoa(listenPort)
	} else if _, err := parsePort(port); err != nil {
		return "", err
	}
	// One spelling per address: the canonical form of an IP literal, a host name in lower case.
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.Unmap().String()
	} else {
		host = strings.ToLower(host)
	}
	return net.JoinHostPort(host, port), nil
}

func splitIPPort(s string) (net.IP, int, error) {
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return nil, 0, err
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return nil, 0, fmt.Errorf("%q is not an IP address", host)
	}
	p, err := parsePort(port)
	if err != nil {
		return nil, 0, err
	}
	return ip, p, nil
}

// parsePort accepts only the canonical decimal form, so one port has one spelling: the process registry of
// listener ports compares them as text.
func parsePort(s string) (int, error) {
	p, err := strconv.Atoi(s)
	if err != nil || p < 1 || p > 65535 || strconv.Itoa(p) != s {
		return 0, fmt.Errorf("invalid port %q", s)
	}
	return p, nil
}
