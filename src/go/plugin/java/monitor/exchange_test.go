// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/stretchr/testify/require"
)

// grantWriter records the grants sent to the worker until one cannot be delivered.
type grantWriter struct {
	strings.Builder
	undelivered string
}

func (w *grantWriter) Write(p []byte) (int, error) {
	if string(p) == w.undelivered+"\n" {
		return 0, io.ErrClosedPipe
	}
	return w.Builder.Write(p)
}

func TestExchange(t *testing.T) {
	const (
		contacted = "CONTACT\n"
		loading   = "CONTACT\nLOAD\n"
	)
	var (
		stopped       = result(protocol.Blocked, "Worker stopped before loading")
		unavailable   = result(protocol.Blocked, "JVM or instrumentation unavailable")
		stackRefused  = result(protocol.Blocked, "Unsupported Spring Boot, Tomcat or HikariCP application")
		configRefused = result(protocol.Blocked, "Existing instrumentation or conflicting telemetry configuration")
		jvmRefused    = result(protocol.Blocked, "Unsupported JVM version or vendor")
		withdrawn     = result(protocol.Blocked, "withdrawn")
		interrupted   = result(protocol.Unknown, "Load handoff interrupted, no automatic retry")
		unknown       = result(protocol.Unknown, "Agent load outcome unknown, no automatic retry")
		loaded        = result(protocol.Attached, "Agent load acknowledged")
	)
	tests := map[string]struct {
		words       string
		deny        string
		undelivered string
		granted     string
		want        protocol.AttachResult
	}{
		"no words":              {words: "", want: stopped},
		"unsupported stack":     {words: "STACK\n", want: stackRefused},
		"malformed sequence":    {words: "LOAD\nACK\n", want: unavailable},
		"contact denied":        {words: contacted, deny: contactStage, want: withdrawn},
		"contact undelivered":   {words: contacted, undelivered: contactStage, want: stopped},
		"unsupported runtime":   {words: "CONTACT\nJDK\n", granted: contacted, want: jvmRefused},
		"existing SDK":          {words: "CONTACT\nCONFIG\n", granted: contacted, want: configRefused},
		"stopped after contact": {words: contacted, granted: contacted, want: stopped},
		"withdrawn before load": {words: loading, deny: loadStage, granted: contacted, want: withdrawn},
		"load undelivered":      {words: loading, undelivered: loadStage, granted: contacted, want: interrupted},
		"load acknowledged":     {words: "CONTACT\nLOAD\nACK\n", granted: loading, want: loaded},
		"no acknowledgement":    {words: loading, granted: loading, want: unknown},
		"late refusal":          {words: "CONTACT\nLOAD\nBLOCKED\n", granted: loading, want: unknown},
		"late stack refusal":    {words: "CONTACT\nLOAD\nSTACK\n", granted: loading, want: unknown},
		"late runtime refusal":  {words: "CONTACT\nLOAD\nJDK\n", granted: loading, want: unknown},
		"unexpected data":       {words: "CONTACT\nLOAD\nsecret\n", granted: loading, want: unknown},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			input := &grantWriter{undelivered: test.undelivered}
			asked := []string{}
			got := exchange(input, strings.NewReader(test.words), func(stage string) error {
				asked = append(asked, stage)
				if stage == test.deny {
					return errors.New("withdrawn")
				}
				return nil
			})
			require.Equal(t, test.want, got)
			require.Equal(t, test.granted, input.String())
			require.Equal(t, []string{contactStage, loadStage}[:len(asked)], asked)
		})
	}
}
