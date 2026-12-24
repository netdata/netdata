// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
)

type zpoolEntry struct {
	allocBytes string
	freeBytes  string
	fragPerc   string
	capPerc    string
	health     string
}

func (c *Collector) queryPools(ctx context.Context) (map[string]zpoolEntry, error) {
	bs, err := c.exec.list(ctx)
	if err != nil {
		return nil, fmt.Errorf("zpool list: %w", err)
	}
	pools, err := parseZpoolListOutput(bs)
	if err != nil {
		return nil, fmt.Errorf("bad zpool list output: %w", err)
	}
	return pools, nil
}

func parseZpoolListOutput(bs []byte) (map[string]zpoolEntry, error) {
	/*
	   # zpool list -p
	   NAME          SIZE       ALLOC         FREE  EXPANDSZ   FRAG    CAP  DEDUP  HEALTH  ALTROOT
	   rpool  21367462298  9051643576  12240656794         -     33     42   1.00  ONLINE  -
	   zion             -           -            -         -      -      -      -  FAULTED -
	*/

	var headers []string
	zpools := make(map[string]zpoolEntry)
	sc := bufio.NewScanner(bytes.NewReader(bs))

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}

		if len(headers) == 0 {
			if !strings.HasPrefix(line, "NAME") {
				return nil, fmt.Errorf("missing headers (line '%s')", line)
			}
			headers = strings.Fields(strings.ToLower(line))
			continue
		}

		values := strings.Fields(line)
		if len(values) != len(headers) {
			return nil, fmt.Errorf("unequal columns: headers(%d) != values(%d)", len(headers), len(values))
		}

		var name string
		var zpool zpoolEntry

		for i, v := range values {
			switch headers[i] {
			case "name":
				name = v
			case "alloc":
				zpool.allocBytes = v
			case "free":
				zpool.freeBytes = v
			case "frag":
				zpool.fragPerc = v
			case "cap":
				zpool.capPerc = v
			case "health":
				zpool.health = strings.ToLower(v)
			}
		}

		if name != "" && zpool.health != "" {
			zpools[name] = zpool
		}
	}

	if err := sc.Err(); err != nil {
		return nil, err
	}

	if len(zpools) == 0 {
		return nil, errors.New("no pools found")
	}

	return zpools, nil
}
