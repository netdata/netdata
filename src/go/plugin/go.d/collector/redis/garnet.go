// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"context"
	"time"
)

// garnetFieldNames maps Garnet fields to the Redis fields with the same meaning:
//   - proc_physical_memory_size is the resident set size of the process;
//   - total_found and total_notfound count the key lookups that found and did not find the key.
var garnetFieldNames = map[string]string{
	"proc_physical_memory_size": "used_memory_rss",
	"total_found":               "keyspace_hits",
	"total_notfound":            "keyspace_misses",
}

func (i *serverInfo) normalizeGarnet() {
	for garnetName, redisName := range garnetFieldNames {
		if value, ok := i.fields[garnetName]; ok {
			i.fields[redisName] = value
		}
	}
	// Garnet always reports execution times as 0.
	for idx := range i.commands {
		i.commands[idx].timed = false
	}
}

// garnetSamplingDisabled reports whether Stats and Clients hold placeholders instead of measurements. Garnet reports
// monitor_task before these sections.
func (i *serverInfo) garnetSamplingDisabled() bool {
	return i.fields["monitor_task"] == "disabled"
}

// queryGarnetSections returns the sections that Garnet leaves out of INFO ALL. A failed section is empty.
func (c *Collector) queryGarnetSections(ctx context.Context) (keyspace, commandstats string) {
	keyspace = c.garnetKeyspace.get(func() string {
		// The client retries requests that time out, and each request starts another scan. After the deadline it doesn't.
		ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
		defer cancel()

		reply, err := c.rdb.Info(ctx, "keyspace").Result()
		if err != nil {
			c.Limit("redis:garnet-keyspace", 1, time.Hour).Warningf("garnet: INFO keyspace: %v", err)
			return ""
		}
		return reply
	})

	commandstats, err := c.rdb.Info(ctx, "commandstats").Result()
	if err != nil {
		c.Debugf("garnet: INFO commandstats: %v", err)
		return keyspace, ""
	}
	return keyspace, commandstats
}

// garnetKeyspaceRefreshEvery limits how often the keyspace section is requested: Garnet has no key counters, so it
// scans the whole store to answer.
const garnetKeyspaceRefreshEvery = 30 * time.Second

// garnetKeyspaceCache keeps the last reply between requests. After a failed request there are no key counts until the
// next one, because the old counts may be wrong.
type garnetKeyspaceCache struct {
	reply       string
	requestedAt time.Time
}

func (k *garnetKeyspaceCache) get(request func() string) string {
	if time.Since(k.requestedAt) >= garnetKeyspaceRefreshEvery {
		k.requestedAt = time.Now()
		k.reply = request()
	}
	return k.reply
}
