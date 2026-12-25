// SPDX-License-Identifier: GPL-3.0-or-later

package pika

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/blang/semver/v4"
)

func (c *Collector) collectInfo(ctx context.Context, metrics *collectorMetrics) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	reply, err := c.pdb.Info(ctx, "all").Result()
	if err != nil {
		return fmt.Errorf("INFO all: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if !c.identified {
		version, err := pikaVersion(reply)
		if err != nil {
			return fmt.Errorf("identify server: %w", err)
		}
		c.Debugf("Pika version %s", version)
		c.identified = true
	}

	if !parseInfo(reply, metrics) {
		return errors.New("INFO all: no numeric metrics")
	}
	return ctx.Err()
}

// pika_version:3.4.0
var reVersion = regexp.MustCompile(`([a-z]+)_version:(\d+\.\d+\.\d+)`)

func pikaVersion(reply string) (string, error) {
	for line := range strings.Lines(reply) {
		if !strings.Contains(line, "_version") {
			continue
		}
		match := reVersion.FindStringSubmatch(line)
		if match == nil {
			return "", errors.New("invalid version property")
		}
		if match[1] != "pika" {
			return "", fmt.Errorf("unsupported server %q, want pika", match[1])
		}
		if _, err := semver.Parse(match[2]); err != nil {
			return "", err
		}
		return match[2], nil
	}
	return "", errors.New("no version property")
}
