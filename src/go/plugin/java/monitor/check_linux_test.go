// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"context"
	"io"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestCheckRefusesConfinedJVM(t *testing.T) {
	r, req := newTarget(t), testRequest()
	r.WriteOf(req.PID, "attr/current", "orders (enforce)\n")
	want := result(protocol.Blocked, protocol.RefusalDetail(protocol.RefusedConfined))
	require.Equal(t, want, check(t.Context(), r.Dir, req))
}

// The answer counts only when the worker also ends well.
func TestAskWorker(t *testing.T) {
	unavailable := result(protocol.Blocked, protocol.RefusalDetail(""))
	for name, test := range map[string]struct {
		script string
		ended  bool
		want   protocol.Result
	}{
		"ready":                {script: "echo READY", want: result(protocol.Ready, "")},
		"refused":              {script: "echo STACK", want: result(protocol.Blocked, protocol.RefusalDetail("stack"))},
		"ready, then an error": {script: "echo READY; exit 1", want: unavailable},
		"ready, then a signal": {script: "echo READY; kill -9 $$", want: unavailable},
		"no answer":            {script: "true", want: unavailable},
		"ready, but out of time": {
			script: "echo READY", ended: true,
			want: result(protocol.Unknown, "The check of the application did not finish. Restart the job to repeat it."),
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			got := askWorker(ctx, func(exchange func(io.Writer, io.Reader)) error {
				cmd := exec.Command("/bin/sh", "-c", test.script)
				output, err := cmd.StdoutPipe()
				require.NoError(t, err)
				err = supervise(t.Context(), cmd, nil, func() { exchange(io.Discard, output) })
				if test.ended {
					cancel()
				}
				return err
			})
			require.Equal(t, test.want, got)
		})
	}
}
