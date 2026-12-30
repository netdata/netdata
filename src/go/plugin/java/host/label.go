// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

// maxLabelText keeps labels far below the 128 characters that the dashboard accepts.
const maxLabelText = 64

// labelJVMs gives each JVM the value that tells its charts from those of all others. It
// stays the same as long as the JVM and the plugin run. The only JVM of its application
// in a running service gets the value of this service, so its charts continue those of
// the JVM before it. Any other JVM gets a value of its own, because nothing tells which
// one it replaces.
func labelJVMs(targets []*target, known map[procfs.ID]*target) {
	type place struct {
		application jvm.Application
		service     string
	}
	replicas := make(map[place]int)
	taken := make(map[string]bool)
	for _, t := range targets {
		replicas[place{t.Application, t.RunningUnit}]++
		if previous := known[t.ID]; previous != nil && previous.Application == t.Application {
			t.label = previous.label
			taken[t.label] = true
		}
	}
	for _, t := range targets {
		if t.label != "" {
			continue
		}
		t.label = serviceLabel(t.Process)
		if t.RunningUnit == "" || replicas[place{t.Application, t.RunningUnit}] > 1 || taken[t.label] {
			t.label = processLabel(t.Process)
		}
		taken[t.label] = true
	}
}

// serviceLabel is the same for all JVMs of one application in one running service.
func serviceLabel(p jvm.Process) string {
	return labelText(p) + "-" + shortHash(p.Application.Name, p.RunningUnit)
}

// processLabel has the PID, so that people find the JVM.
func processLabel(p jvm.Process) string {
	return fmt.Sprintf("%s-%d-%s", labelText(p), p.PID, shortHash(p.Application.Name, p.RunningUnit, p.ID.String()))
}

// labelText names the service, or the application outside a service. The dashboard opens
// charts only for labels of these characters.
func labelText(p jvm.Process) string {
	text := cmp.Or(strings.TrimSuffix(p.RunningUnit, ".service"), p.Application.Name, unnamedApplication)
	text = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-':
			return r
		default:
			return '_'
		}
	}, text)
	return text[:min(len(text), maxLabelText)]
}

func shortHash(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:4])
}
