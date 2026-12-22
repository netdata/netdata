// SPDX-License-Identifier: GPL-3.0-or-later

package dnsquery

import (
	"fmt"
	"net"
	"strconv"
)

// initServers returns the configured servers, or the system's resolvers when none are configured.
func (c *Collector) initServers() ([]string, error) {
	if len(c.Servers) > 0 {
		return c.Servers, nil
	}
	path, servers, err := readSystemNameservers()
	if err != nil {
		return nil, err
	}
	if len(servers) == 0 {
		return nil, fmt.Errorf("no nameservers in %s", path)
	}
	c.Debugf("using the nameservers in %s: %v", path, servers)
	return servers, nil
}

// initQueries binds the instruments of every server and record type pair once: the set is fixed for the job.
func (c *Collector) initQueries(servers []string) []query {
	network := string(c.Network.Normalized())
	recordTypes := c.recordTypes()

	queries := make([]query, 0, len(servers)*len(recordTypes))
	for _, server := range servers {
		address := net.JoinHostPort(server, strconv.Itoa(c.Port))
		for _, recordType := range recordTypes {
			queries = append(queries, query{
				address:    address,
				recordType: recordType,
				qtype:      queryTypes[recordType],
				status:     c.metrics.status.WithLabelValues(server, recordType, network),
				time:       c.metrics.time.WithLabelValues(server, recordType, network),
			})
		}
	}
	return queries
}
