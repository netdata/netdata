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
		stopped      = result(protocol.Blocked, "Worker stopped before loading"+tryAgain)
		unavailable  = result(protocol.Blocked, protocol.RefusalDetail(""))
		stackRefused = result(protocol.Blocked, protocol.RefusalDetail("stack"))
		otherRefused = result(protocol.Blocked, protocol.RefusalDetail("other dd-java-agent.jar"))
		jvmRefused   = result(protocol.Blocked, protocol.RefusalDetail("jdk"))
		withdrawn    = result(protocol.Blocked, "withdrawn")
		interrupted  = result(protocol.Unknown, "Load handoff interrupted"+noRetry)
		unknown      = result(protocol.Unknown, "Agent load outcome unknown"+noRetry)
		loaded       = result(protocol.Attached, "Agent load acknowledged")
	)
	tests := map[string]struct {
		words       string
		deny        string
		undelivered string
		granted     string
		want        protocol.Result
	}{
		"no words":              {words: "", want: stopped},
		"unsupported stack":     {words: "STACK\n", want: stackRefused},
		"hidden bundle":         {words: "HIDDEN\n", want: result(protocol.Blocked, protocol.RefusalDetail("hidden"))},
		"malformed sequence":    {words: "LOAD\nACK\n", want: unavailable},
		"contact denied":        {words: contacted, deny: contactStage, want: withdrawn},
		"contact undelivered":   {words: contacted, undelivered: contactStage, want: stopped},
		"unsupported runtime":   {words: "CONTACT\nJDK\n", granted: contacted, want: jvmRefused},
		"too little memory":     {words: "CONTACT\nM30\n", granted: contacted, want: result(protocol.Blocked, protocol.RefusalDetail("m30"))},
		"other agent":           {words: "CONTACT\nOTHER dd-java-agent.jar\n", granted: contacted, want: otherRefused},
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

func TestReadCheck(t *testing.T) {
	for words, want := range map[string]protocol.Result{
		"READY\n":            result(protocol.Ready, ""),
		"BOOT 3.5.6 3.5.7\n": result(protocol.Blocked, protocol.RefusalDetail("boot 3.5.6 3.5.7")),
		"OPTIONS\n":          result(protocol.Blocked, protocol.RefusalDetail("options")),
		"H30\n":              result(protocol.Blocked, protocol.RefusalDetail("h30")),
		"HIDDEN\n":           result(protocol.Blocked, protocol.RefusalDetail("hidden")),
		"BLOCKED\n":          result(protocol.Blocked, protocol.RefusalDetail("")),
		"READY secret\n":     result(protocol.Blocked, protocol.RefusalDetail("")),
		"STACK\nREADY\n":     result(protocol.Blocked, protocol.RefusalDetail("stack")),
		"":                   result(protocol.Blocked, protocol.RefusalDetail("")),
		"ready\n":            result(protocol.Blocked, protocol.RefusalDetail("")),
		strings.Repeat("x", maxWorkerOutput+1) + "\n": result(protocol.Blocked, protocol.RefusalDetail("")),
	} {
		require.Equal(t, want, readCheck(strings.NewReader(words)), "%.20q", words)
	}
}
