// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

const (
	serverRedis   = "redis" // also Valkey, Dragonfly and KeyDB, whose first version field is redis_version
	serverKvrocks = "kvrocks"
	serverGarnet  = "garnet"
)

var supportedServers = []string{serverRedis, serverKvrocks, serverGarnet}

// ownVersionFields name their server wherever they appear in the reply. These servers also report a redis_version,
// the Redis version they are compatible with.
var ownVersionFields = []string{"garnet_version", "kvrocks_version"}

// redis_version:6.0.9
var reVersion = regexp.MustCompile(`([a-z]+)_version:(\d+\.\d+\.\d+)`)

// identifyServer returns the server and its version from an INFO reply: the one in ownVersionFields, or else the one
// named by the first version field.
func identifyServer(reply string) (server, version string, err error) {
	var versionLine string
	for line := range strings.Lines(reply) {
		line = strings.TrimSpace(line)
		if field, _, _ := strings.Cut(line, ":"); slices.Contains(ownVersionFields, field) {
			versionLine = line
			break
		}
		if versionLine == "" && strings.Contains(line, "_version") {
			versionLine = line
		}
	}
	if versionLine == "" {
		return "", "", errors.New("no version in the INFO reply")
	}

	match := reVersion.FindStringSubmatch(versionLine)
	if match == nil {
		return "", "", fmt.Errorf("unexpected version format '%s'", versionLine)
	}

	server, version = match[1], match[2]
	if !slices.Contains(supportedServers, server) {
		return "", "", fmt.Errorf(
			"unsupported server '%s' (supported: %s)",
			server,
			strings.Join(supportedServers, ", "),
		)
	}
	return server, version, nil
}
