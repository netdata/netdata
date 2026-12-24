// SPDX-License-Identifier: GPL-3.0-or-later

package spigotmc

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
)

var (
	reTPS = regexp.MustCompile(
		`(?ms)(?P<tps_1min>\d+.\d+),.*?(?P<tps_5min>\d+.\d+),.*?(?P<tps_15min>\d+.\d+).*?$.*?(?P<mem_used>\d+)/(?P<mem_alloc>\d+)[^:]+:\s*(?P<mem_max>\d+)`,
	)
	reList      = regexp.MustCompile(`(?P<players>\d+)/?(?P<hidden_players>\d+)?.*?(?P<total_players>\d+)`)
	reCleanResp = regexp.MustCompile(`§.`)
)

type serverStats struct {
	players  float64
	tps1min  float64
	tps5min  float64
	tps15min float64
	memUsed  float64
	memAlloc float64
}

func (c *Collector) collect(ctx context.Context) (serverStats, error) {
	if c.conn == nil {
		if err := ctx.Err(); err != nil {
			return serverStats{}, err
		}
		conn := c.newConn(c.Config)
		if err := conn.connect(); err != nil {
			return serverStats{}, fmt.Errorf("connect to RCON: %w", err)
		}
		c.conn = conn
	}

	if err := ctx.Err(); err != nil {
		return serverStats{}, err
	}
	var stats serverStats
	if err := c.collectTPS(&stats); err != nil {
		c.Cleanup(ctx)
		return serverStats{}, fmt.Errorf("failed to collect '%s': %w", cmdTPS, err)
	}
	if err := ctx.Err(); err != nil {
		return serverStats{}, err
	}
	if err := c.collectList(&stats); err != nil {
		c.Cleanup(ctx)
		return serverStats{}, fmt.Errorf("failed to collect '%s': %w", cmdList, err)
	}
	return stats, ctx.Err()
}

func (c *Collector) collectTPS(stats *serverStats) error {
	resp, err := c.conn.queryTps()
	if err != nil {
		return err
	}

	return parseResponse(resp, reTPS, func(name string, value float64) {
		switch name {
		case "tps_1min":
			stats.tps1min = value
		case "tps_5min":
			stats.tps5min = value
		case "tps_15min":
			stats.tps15min = value
		case "mem_used":
			stats.memUsed = value
		case "mem_alloc":
			stats.memAlloc = value
		}
	})
}

func (c *Collector) collectList(stats *serverStats) error {
	resp, err := c.conn.queryList()
	if err != nil {
		return err
	}

	return parseResponse(resp, reList, func(name string, value float64) {
		switch name {
		case "players", "hidden_players":
			stats.players += value
		}
	})
}

func parseResponse(resp string, re *regexp.Regexp, fn func(string, float64)) error {
	if resp == "" {
		return errors.New("empty response")
	}

	resp = reCleanResp.ReplaceAllString(resp, "")

	matches := re.FindStringSubmatch(resp)
	if len(matches) == 0 {
		return errors.New("regexp does not match")
	}

	for i, name := range re.SubexpNames() {
		if name == "" || len(matches) <= i || matches[i] == "" {
			continue
		}
		val := matches[i]

		v, err := strconv.ParseFloat(val, 64)
		if err != nil {
			return fmt.Errorf("failed to parse key '%s' value '%s': %v", name, val, err)
		}

		fn(name, v)
	}

	return nil
}
