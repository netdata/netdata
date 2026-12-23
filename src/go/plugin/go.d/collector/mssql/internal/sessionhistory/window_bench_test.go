// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// Select the first hour of a month of ten-second samples, with blockers and reports written after the last sample.
// The scan must still see late reports. Retained samples and spans should scale with the selected hour.
// Timing depends on the local disk and is not a CI threshold.
func BenchmarkStream_WindowOldHour(b *testing.B) {
	ctx := b.Context()
	start := time.Now().Add(-29 * 24 * time.Hour).Truncate(time.Second)
	const interval = 10 * time.Second
	root := b.TempDir()
	dir := filepath.Join(root, eventjournal.JobStreamName("local"))
	host := eventjournal.NewHostIdentity(func() eventjournal.HostConfig {
		return eventjournal.HostConfig{
			StateDir: b.TempDir(),
		}
	})
	identity, err := host.Fresh()
	require.NoError(b, err)
	writer, err := eventjournal.OpenWriter(ctx, eventjournal.WriterConfig[*row]{
		Dir:                 dir,
		Source:              journalName,
		Policy:              DefaultPolicy(),
		Host:                identity,
		UniqueOwnerRealtime: true,
		Encoder:             rowEncoder{},
	})
	require.NoError(b, err)
	require.NoError(b, writer.Start())
	defer func() { require.NoError(b, writer.Close()) }()
	write := func(r *row) {
		r.job = "local"
		err := writer.Write(r)
		if err == eventjournal.ErrQueueFull {
			require.NoError(b, writer.Flush())
			err = writer.Write(r)
		}
		require.NoError(b, err)
	}
	gap := Gap{
		From:    start.Add(30 * time.Minute),
		To:      start.Add(40 * time.Minute),
		Result:  GapComplete,
		Samples: 5,
		MinWait: 20 * time.Second,
	}
	blocker := &Session{
		ID:              51,
		Head:            HeadSession,
		BlockedSessions: 1,
	}
	for i := 1; i <= int(29*24*time.Hour/interval); i++ {
		at := start.Add(time.Duration(i) * interval)
		if at.After(gap.From) && !at.After(gap.To) {
			continue
		}
		sample := &Sample{
			ID:         strconv.Itoa(i),
			Source:     SourceAgent,
			Time:       at,
			ServerTime: at,
			Interval:   interval,
		}
		if i%6 == 0 {
			sample.Heads, sample.BlockedSessions, sample.Sessions, sample.StoredSessions = 1, 1, 2, 1
			write(&row{
				sample:  sample,
				session: blocker,
			})
		}
		write(&row{
			sample: sample,
		})
	}
	for i := range gap.Samples {
		at := gap.From.Add(time.Duration(i+1) * time.Minute)
		sample := &Sample{
			ID:              gap.SampleIDPrefix() + strconv.Itoa(i),
			Source:          SourceReport,
			Time:            at,
			ServerTime:      at,
			Interval:        interval,
			Sessions:        2,
			Heads:           1,
			BlockedSessions: 1,
			StoredSessions:  1,
		}
		write(&row{
			sample:  sample,
			session: blocker,
		})
		write(&row{
			sample: sample,
		})
	}
	gap.Time = start.Add(29 * 24 * time.Hour)
	write(&row{
		gap: &gap,
	})
	require.NoError(b, writer.Flush())

	streams, err := NewStore(root, eventjournal.NewHostIdentity(eventjournal.DefaultHostConfig)).Streams()
	require.NoError(b, err)
	require.Len(b, streams, 1)
	stream := streams[0]
	to := start.Add(time.Hour)
	b.ReportAllocs()
	for b.Loop() {
		window, err := stream.Window(ctx, start, to)
		if err != nil {
			b.Fatal(err)
		}
		if len(window.Committed) != 305 || len(window.Unsampled) != 1 || window.Unsampled[0].Text != gap.Summary() {
			b.Fatal("the window lost sample markers or late reports")
		}
	}
}
