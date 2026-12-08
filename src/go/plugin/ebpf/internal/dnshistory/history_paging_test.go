// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"fmt"
	"testing"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/require"
)

func TestQueryViewTracksFileIdentity(t *testing.T) {
	var store Store
	files := []sdkjournal.RootRetentionFile{{
		Path: "dns.journal", Active: true, MachineID: sdkjournal.UUID{1}, SeqnumID: sdkjournal.UUID{2},
		Entries: 1, HeadSeqnum: 1, HeadRealtime: 10, TailRealtime: 10,
	}}
	store.observeQueryFiles(files)
	first := store.QueryView()
	require.NotNil(t, first)

	files[0].Entries++
	files[0].TailRealtime++
	store.observeQueryFiles(files)
	require.Same(t, first, store.QueryView(), "append preserves the populated file's identity")

	files[0].HeadSeqnum += 2
	store.observeQueryFiles(files)
	rotated := store.QueryView()
	require.NotSame(t, first, rotated, "rotation replaces the identity at the active path")
	store.observeQueryFiles(nil)
	require.NotSame(t, rotated, store.QueryView(), "retention removal changes the file set")
}

func TestQueryViewChecksPagingPastFileMarkLimit(t *testing.T) {
	var store Store
	files := make([]sdkjournal.RootRetentionFile, maxFileMarks+1)
	paths := make([]string, len(files))
	for i := range files {
		at := uint64(i+1) * 2
		paths[i] = fmt.Sprintf("%04d.journal", i)
		files[i] = sdkjournal.RootRetentionFile{
			Path: paths[i], MachineID: sdkjournal.UUID{1}, SeqnumID: sdkjournal.UUID{2},
			Entries: 1, HeadSeqnum: uint64(i + 1), HeadRealtime: at, TailRealtime: at,
		}
	}
	store.observeQueryFiles(files[:maxFileMarks])
	require.NotNil(t, store.QueryView())

	last := &files[maxFileMarks]
	paths[maxFileMarks] = "dns.journal"
	last.Path, last.Active = paths[maxFileMarks], true
	last.MachineID, last.SeqnumID = sdkjournal.UUID{3}, sdkjournal.UUID{4}
	store.observeQueryFiles(files)
	require.NotNil(t, store.QueryView(), "initial inventory remains available past the file mark limit")
	require.False(t, store.QueryView().PagingAmbiguous(0))
	require.True(t, store.QueryView().MatchesFiles(paths))
	require.False(t, store.QueryView().MatchesFiles(paths[:maxFileMarks]))
	unverified := append([]string(nil), paths...)
	unverified[maxFileMarks] = "unknown.journal"
	require.False(t, store.QueryView().MatchesFiles(unverified))

	first := store.QueryView()
	last.Entries++
	last.TailRealtime++
	store.observeQueryFiles(files)
	require.Same(t, first, store.QueryView(), "append preserves the populated file's identity")
	last.HeadSeqnum++
	store.observeQueryFiles(files)
	rotated := store.QueryView()
	require.NotSame(t, first, rotated, "rotation replaces the identity at the active path")
	require.True(t, rotated.MatchesFiles(paths))
	last.SeqnumID = sdkjournal.UUID{5}
	store.observeQueryFiles(files)
	require.NotSame(t, rotated, store.QueryView(), "a new chain replaces the identity at the active path")
	require.True(t, store.QueryView().MatchesFiles(paths))

	boundary := files[maxFileMarks-1].TailRealtime
	last.HeadRealtime = boundary
	last.Entries++
	store.observeQueryFiles(files)
	require.True(t, store.QueryView().PagingAmbiguous(boundary))
	require.False(t, store.QueryView().PagingAmbiguous(boundary+1))

	store.observeQueryFiles(files[:maxFileMarks])
	require.NotNil(t, store.QueryView())
	require.False(t, store.QueryView().PagingAmbiguous(boundary))
	require.True(t, store.QueryView().MatchesFiles(paths[:maxFileMarks]))
	require.False(t, store.QueryView().MatchesFiles(paths))

	last.HeadRealtime = boundary + 1
	store.observeQueryFiles(files)
	store.observeQueryFiles(nil)
	require.True(t, store.QueryView().MatchesFiles(nil))
}
