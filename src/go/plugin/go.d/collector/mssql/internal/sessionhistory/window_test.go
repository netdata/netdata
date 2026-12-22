// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStream_Window(t *testing.T) {
	const (
		unknown = "Nothing is stored for this time"
		timeout = "Sample failed: timeout"
	)
	start := time.Now().Add(-time.Hour).Truncate(time.Second)
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	// A sample every 10 seconds, the first one at from.
	samples := func(from, to int) []Sample {
		var out []Sample
		for s := from; s <= to; s += 10 {
			out = append(out, Sample{
				ID:       fmt.Sprintf("s%d", s),
				Source:   SourceAgent,
				Time:     at(s),
				Interval: 10*time.Second - time.Millisecond,
			})
		}
		return out
	}
	blocking := samples(10, 60)
	blocking[2].BlockedSessions = 2
	blocking[5].BlockedSessions = 1
	reported := Sample{
		ID:              "r1",
		Source:          SourceReport,
		Time:            at(200),
		Interval:        10 * time.Second,
		BlockedSessions: 1,
	}
	openGap := Gap{
		From:   at(60),
		To:     at(290),
		Result: GapOpen,
	}
	closedGap := openGap
	closedGap.Result, closedGap.MinBlock, closedGap.Samples = GapComplete, 40*time.Second, 1

	tests := map[string]struct {
		samples  []Sample
		failures []Failure
		gaps     []Gap
		from, to int
		want     []string
		blocking []string
	}{
		"sampled all the time": {
			samples:  blocking,
			to:       60,
			blocking: []string{"s30", "s60"},
		},
		"the next sample is still to come": {
			samples: samples(10, 60),
			to:      84,
		},
		"samples outside of the window do not count": {
			samples:  blocking,
			from:     31,
			to:       55,
			blocking: nil,
		},
		"an empty history": {
			to:   60,
			want: []string{"0-60 " + unknown},
		},
		"before the first sample": {
			samples: samples(110, 200),
			to:      200,
			want:    []string{"0-100 " + unknown},
		},
		"a time without samples": {
			samples: append(samples(10, 60), samples(80, 120)...),
			to:      120,
			want:    []string{"60-70 " + unknown},
		},
		"sampling fails since before the window": {
			samples:  samples(10, 60),
			failures: []Failure{{Time: at(20), Reason: "permission"}, {Time: at(70), Reason: "timeout"}},
			from:     100,
			to:       200,
			want:     []string{"100-200 " + timeout},
		},
		"sampling never worked": {
			failures: []Failure{{Time: at(10), Reason: "timeout"}},
			from:     100,
			to:       200,
			want:     []string{"100-200 " + timeout},
		},
		"a window inside a gap": {
			samples: append(samples(10, 60), samples(300, 320)...),
			gaps:    []Gap{openGap},
			from:    100,
			to:      200,
			want:    []string{"100-200 " + openGap.Summary()},
		},
		"a short window inside a gap": {
			samples: append(samples(10, 60), samples(300, 320)...),
			gaps:    []Gap{openGap},
			from:    100,
			to:      104,
			want:    []string{"100-104 " + openGap.Summary()},
		},
		"a short window without samples": {
			samples: append(samples(10, 60), samples(80, 120)...),
			from:    62,
			to:      66,
			want:    []string{"62-66 " + unknown},
		},
		"a window that touches a gap": {
			samples: append(samples(10, 60), samples(300, 320)...),
			gaps:    []Gap{openGap},
			from:    30,
			to:      61,
		},
		"a closed gap with reports": {
			samples:  append(append(samples(10, 60), samples(300, 320)...), reported),
			gaps:     []Gap{openGap, closedGap},
			to:       400,
			want:     []string{"60-290 " + closedGap.Summary(), "320-400 " + unknown},
			blocking: []string{"r1"},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			recorder := newTestRecorder(t, newTestStore(t, t.TempDir()), "local", DefaultPolicy())
			for _, sample := range test.samples {
				require.NoError(t, recorder.AddSample(t.Context(), sample, nil))
			}
			for _, failure := range test.failures {
				require.NoError(t, recorder.AddFailure(t.Context(), failure))
			}
			for _, gap := range test.gaps {
				gap.Time = at(300)
				require.NoError(t, recorder.AddGap(t.Context(), gap))
			}
			require.NoError(t, recorder.Flush(t.Context()))

			window, err := recorder.Window(t.Context(), at(test.from), at(test.to))
			require.NoError(t, err)
			var got []string
			for _, u := range window.Unsampled {
				got = append(
					got,
					fmt.Sprintf("%.0f-%.0f %s", u.From.Sub(start).Seconds(), u.To.Sub(start).Seconds(), u.Text),
				)
			}
			assert.Equal(t, test.want, got)
			var ids []string
			for id := range window.Blocking {
				ids = append(ids, id)
			}
			assert.ElementsMatch(t, test.blocking, ids)
		})
	}
}
