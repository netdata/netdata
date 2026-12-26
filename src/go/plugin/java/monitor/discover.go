// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

var errMixedCredentials = errors.New("mixed process credentials are unsupported")

func credentials(status string) (uid, gid uint32, err error) {
	seen := 0
	mixed := false
	for _, line := range strings.Split(status, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || (f[0] != "Uid:" && f[0] != "Gid:") {
			continue
		}
		if len(f) != 5 {
			return 0, 0, fmt.Errorf("invalid credentials")
		}
		var ids [4]uint32
		for i, v := range f[1:] {
			id, e := strconv.ParseUint(v, 10, 32)
			if e != nil {
				return 0, 0, e
			}
			ids[i] = uint32(id)
		}
		for _, id := range ids {
			if id != ids[1] {
				mixed = true
			}
		}
		if f[0] == "Uid:" {
			uid = ids[1]
			seen |= 1
		} else {
			gid = ids[1]
			seen |= 2
		}
	}
	if seen != 3 {
		return 0, 0, fmt.Errorf("missing credentials")
	}
	if mixed {
		return uid, gid, errMixedCredentials
	}
	return uid, gid, nil
}

// Restrict display names to a short, unambiguous subset of the properties file grammar.
func displayName(s string) string {
	var b strings.Builder
	for _, c := range s {
		if b.Len() >= 128 {
			break
		}
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._-", c) {
			b.WriteRune(c)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// Accept only direct, unambiguous -jar launches. Arguments after the JAR
// belong to the application, including anything resembling a launcher flag.
func application(cmd []byte) (name, reason string) {
	const unsupported = "Requires a direct java -jar launch"
	if len(cmd) == 0 || cmd[len(cmd)-1] != 0 {
		return protocol.UnnamedApplication, "Cannot verify complete Java launch"
	}
	_, rest, _ := strings.Cut(string(cmd), "\x00")
	for rest != "" {
		var arg string
		arg, rest, _ = strings.Cut(rest, "\x00")
		switch {
		case arg == "-jar":
			jar, _, _ := strings.Cut(rest, "\x00")
			base := filepath.Base(jar)
			if !strings.HasSuffix(base, ".jar") || strings.HasPrefix(jar, "@") {
				return protocol.UnnamedApplication, unsupported
			}
			return displayName(base), ""
		case strings.HasPrefix(arg, "-javaagent:"), strings.HasPrefix(arg, "-agentlib:"),
			strings.HasPrefix(arg, "-agentpath:"), strings.HasPrefix(arg, "-Xrun"),
			strings.HasPrefix(strings.ToLower(arg), "-dotel."):
			return protocol.UnnamedApplication, "Existing instrumentation or OpenTelemetry configuration"
		case arg == "-XX:+DisableAttachMechanism", arg == "-XX:-EnableDynamicAgentLoading":
			return protocol.UnnamedApplication, "JVM launch disallows attachment or agent loading"
		case strings.HasPrefix(arg, "-D"), strings.HasPrefix(arg, "-X"), arg == "-server", arg == "-ea", arg == "-da":
			continue
		default:
			return protocol.UnnamedApplication, unsupported
		}
	}
	return protocol.UnnamedApplication, unsupported
}
