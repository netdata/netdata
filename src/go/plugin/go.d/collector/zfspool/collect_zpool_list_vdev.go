// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"strings"
)

type vdevEntry struct {
	name   string
	vdev   string // The full path of the vdev within the zpool hierarchy.
	health string

	// Represents the nesting level of the vdev within the zpool hierarchy, based on indentation.
	// A level of -1 indicates the root vdev (the pool itself).
	level int
}

func (c *Collector) queryVdevs(ctx context.Context, pool string) ([]vdevEntry, error) {
	bs, err := c.exec.listWithVdev(ctx, pool)
	if err != nil {
		return nil, fmt.Errorf("zpool list vdevs for pool %q: %w", pool, err)
	}
	vdevs, err := parseZpoolListVdevOutput(bs)
	if err != nil {
		return nil, fmt.Errorf("bad zpool list vdev output for pool %q: %w", pool, err)
	}
	return vdevs, nil
}

func parseZpoolListVdevOutput(bs []byte) ([]vdevEntry, error) {
	var headers []string
	var vdevs []vdevEntry
	sc := bufio.NewScanner(bytes.NewReader(bs))

	for sc.Scan() {
		line := sc.Text()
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
		if len(values) == 0 || len(values) > len(headers) {
			return nil, fmt.Errorf(
				"unexpected columns: headers(%d)  values(%d) (line '%s')",
				len(headers),
				len(values),
				line,
			)
		}

		vdev := vdevEntry{
			level: len(line) - len(strings.TrimLeft(line, " ")),
		}

		for i, v := range values {
			switch headers[i] {
			case "name":
				vdev.name = v
			case "health":
				vdev.health = strings.ToLower(v)
			}
		}

		if vdev.name != "" {
			if len(vdevs) == 0 {
				vdev.level = -1 // Pool
			}
			vdevs = append(vdevs, vdev)
		}
	}

	if err := sc.Err(); err != nil {
		return nil, err
	}

	// set parent/child relationships
	for i := range vdevs {
		v := &vdevs[i]

		switch i {
		case 0:
			v.vdev = v.name
		default:
			// find parent with a lower level
			for j := i - 1; j >= 0; j-- {
				if vdevs[j].level < v.level {
					v.vdev = vdevs[j].vdev + "/" + v.name
					break
				}
			}
			if v.vdev == "" {
				return nil, fmt.Errorf("no parent for vdev '%s'", v.name)
			}
		}
	}

	// first is Pool
	if len(vdevs) < 2 {
		return nil, fmt.Errorf("no vdevs found")
	}

	return vdevs[1:], nil
}
