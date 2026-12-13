// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"fmt"
	"testing"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/require"
)

func TestQueryViewTracksFileIdentity(t *testing.T) {
	var view *QueryView
	files := []sdkjournal.RootRetentionFile{{
		Path: "dns.journal", Active: true, MachineID: sdkjournal.UUID{1}, SeqnumID: sdkjournal.UUID{2},
		Entries: 1, HeadSeqnum: 1, HeadRealtime: 10, TailRealtime: 10,
	}}
	view = view.WithFiles(files)
	first := view
	require.NotNil(t, first)

	files[0].Entries++
	files[0].TailRealtime++
	view = view.WithFiles(files)
	require.Same(t, first, view, "append preserves the populated file's identity")

	files[0].HeadSeqnum += 2
	view = view.WithFiles(files)
	rotated := view
	require.NotSame(t, first, rotated, "rotation replaces the identity at the active path")
	view = view.WithFiles(nil)
	require.NotSame(t, rotated, view, "retention removal changes the file set")
}

func TestQueryViewChecksPagingAcrossManyFiles(t *testing.T) {
	const archiveCount = 512
	var view *QueryView
	files := make([]sdkjournal.RootRetentionFile, archiveCount+1)
	paths := make([]string, len(files))
	for i := range files {
		at := uint64(i+1) * 2
		paths[i] = fmt.Sprintf("%04d.journal", i)
		files[i] = sdkjournal.RootRetentionFile{
			Path: paths[i], MachineID: sdkjournal.UUID{1}, SeqnumID: sdkjournal.UUID{2},
			Entries: 1, HeadSeqnum: uint64(i + 1), HeadRealtime: at, TailRealtime: at,
		}
	}
	view = view.WithFiles(files[:archiveCount])
	require.NotNil(t, view)

	last := &files[archiveCount]
	paths[archiveCount] = "dns.journal"
	last.Path, last.Active = paths[archiveCount], true
	last.MachineID, last.SeqnumID = sdkjournal.UUID{3}, sdkjournal.UUID{4}
	view = view.WithFiles(files)
	require.NotNil(t, view, "initial inventory remains available past the file mark limit")
	require.False(t, view.pagingAmbiguous(0))
	require.True(t, view.matchesFiles(paths))
	require.False(t, view.matchesFiles(paths[:archiveCount]))
	unverified := append([]string(nil), paths...)
	unverified[archiveCount] = "unknown.journal"
	require.False(t, view.matchesFiles(unverified))

	first := view
	last.Entries++
	last.TailRealtime++
	view = view.WithFiles(files)
	require.Same(t, first, view, "append preserves the populated file's identity")
	last.HeadSeqnum++
	view = view.WithFiles(files)
	rotated := view
	require.NotSame(t, first, rotated, "rotation replaces the identity at the active path")
	require.True(t, rotated.matchesFiles(paths))
	last.SeqnumID = sdkjournal.UUID{5}
	view = view.WithFiles(files)
	require.NotSame(t, rotated, view, "a new chain replaces the identity at the active path")
	require.True(t, view.matchesFiles(paths))

	boundary := files[archiveCount-1].TailRealtime
	last.HeadRealtime = boundary
	last.Entries++
	view = view.WithFiles(files)
	require.True(t, view.pagingAmbiguous(boundary))
	require.False(t, view.pagingAmbiguous(boundary+1))

	view = view.WithFiles(files[:archiveCount])
	require.NotNil(t, view)
	require.False(t, view.pagingAmbiguous(boundary))
	require.True(t, view.matchesFiles(paths[:archiveCount]))
	require.False(t, view.matchesFiles(paths))

	last.HeadRealtime = boundary + 1
	view = view.WithFiles(files)
	view = view.WithFiles(nil)
	require.True(t, view.matchesFiles(nil))
}
