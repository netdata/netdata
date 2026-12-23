// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScan(t *testing.T) {
	dir := t.TempDir()
	start := time.Now().Add(-time.Hour).UnixMicro()
	at := func(minute int64) int64 { return start + minute*60e6 }
	policy := testPolicy
	policy.MaxDuration = 24 * time.Hour
	policy.RotationDuration = 10 * time.Minute // the entries are in several files
	writer, err := OpenWriter(t.Context(), WriterConfig[*testEvent]{
		Dir:                 dir,
		Source:              testSource,
		Policy:              policy,
		UniqueOwnerRealtime: true,
		Host:                newTestHost(),
		Encoder:             inventoryTestEncoder{},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	require.NoError(t, writer.Start())
	for _, event := range []testEvent{
		{message: "a", kind: "red", realtime: at(0)},
		{message: "b", kind: "green", realtime: at(1)},
		{message: "c", kind: "blue", realtime: at(20)},
		{message: "d", kind: "red", realtime: at(40)},
		{message: "e", kind: "red", realtime: at(20)}, // written late
	} {
		require.NoError(t, writer.Write(&event))
	}
	require.NoError(t, writer.Flush())

	tests := map[string]struct {
		cfg  ScanConfig
		stop int
		want []string
	}{
		"every entry": {
			want: []string{"a", "b", "c", "d", "e"},
		},
		"one value": {
			cfg:  ScanConfig{Matches: []FieldMatch{{"EVENT_KIND", "red"}}},
			want: []string{"a", "d", "e"},
		},
		"values of one field are alternatives": {
			cfg:  ScanConfig{Matches: []FieldMatch{{"EVENT_KIND", "green"}, {"EVENT_KIND", "blue"}}},
			want: []string{"b", "c"},
		},
		"different fields must all match": {
			cfg:  ScanConfig{Matches: []FieldMatch{{"EVENT_KIND", "red"}, {"MESSAGE", "d"}}},
			want: []string{"d"},
		},
		"no entry has the value": {
			cfg: ScanConfig{Matches: []FieldMatch{{"EVENT_KIND", "black"}}},
		},
		"a window finds an entry that was written late": {
			cfg:  ScanConfig{Matches: []FieldMatch{{"EVENT_KIND", "red"}}, FromUsec: uint64(at(20))},
			want: []string{"d", "e"},
		},
		"newest first": {
			cfg:  ScanConfig{Matches: []FieldMatch{{"EVENT_KIND", "red"}}, NewestFirst: true},
			want: []string{"e", "d", "a"},
		},
		"newest first from a time": {
			cfg:  ScanConfig{FromUsec: uint64(at(20)), NewestFirst: true},
			want: []string{"e", "d", "c"},
		},
		"the caller stops": {
			cfg:  ScanConfig{NewestFirst: true},
			stop: 2,
			want: []string{"e", "d"},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			test.cfg.Dir = dir
			var got []string
			for entry, err := range Scan(t.Context(), test.cfg) {
				require.NoError(t, err)
				require.NoError(t, entry.Fields(func(name, value []byte) error {
					if string(name) == "MESSAGE" {
						got = append(got, string(value))
					}
					return nil
				}))
				if len(got) == test.stop {
					break
				}
			}
			assert.Equal(t, test.want, got)
		})
	}

	t.Run("replacement at the active path", func(t *testing.T) {
		var scanErr error
		rotated := false
		for _, err := range Scan(t.Context(), ScanConfig{Dir: dir}) {
			if err != nil {
				scanErr = err
				break
			}
			if !rotated {
				rotated = true
				require.NoError(t, writer.Write(&testEvent{message: "f", kind: "red", realtime: at(59)}))
				require.NoError(t, writer.Flush())
			}
		}
		require.True(t, rotated)
		require.ErrorContains(t, scanErr, "journal file changed during scan")
	})
}

func TestScan_TruncatedTail(t *testing.T) {
	dir, active := abandonedStream(t, retentionModes["owner"])
	data, err := os.ReadFile(active)
	require.NoError(t, err)
	const tailEntryOffset = 264
	last := binary.LittleEndian.Uint64(data[tailEntryOffset:])
	require.Positive(t, last)
	require.NoError(t, os.WriteFile(active, data[:last], 0600))
	for _, newest := range []bool{false, true} {
		var scanErr error
		for _, err := range Scan(t.Context(), ScanConfig{Dir: dir, NewestFirst: newest}) {
			if err != nil {
				scanErr = err
				break
			}
		}
		assert.ErrorContains(t, scanErr, "incomplete journal tail", "a prefix cannot prove the last committed sample")
	}
}

func TestScan_Errors(t *testing.T) {
	scanErrors := func(ctx context.Context, dir string) (errs []error) {
		for _, err := range Scan(ctx, ScanConfig{Dir: dir}) {
			errs = append(errs, err)
		}
		return errs
	}

	dir := t.TempDir()
	errs := scanErrors(t.Context(), filepath.Join(dir, "missing"))
	require.Len(t, errs, 1)
	assert.ErrorContains(t, errs[0], "open journal stream")
	assert.Empty(t, scanErrors(t.Context(), dir), "a stream without files has no entries")

	writeTestStream(t, dir, "owner", "one", "red")
	writeTestStream(t, dir, "owner", "two", "red")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.Equal(t, []error{context.Canceled}, scanErrors(ctx, filepath.Join(dir, "owner")))

	files := streamFiles(t, filepath.Join(dir, "owner"))
	require.NotEmpty(t, files)
	bad := filepath.Join(filepath.Dir(files[0]), "unreadable.journal")
	require.NoError(t, os.WriteFile(bad, []byte("invalid journal"), 0600))
	errs = scanErrors(t.Context(), filepath.Join(dir, "owner"))
	require.NotEmpty(t, errs)
	assert.ErrorContains(t, errs[len(errs)-1], "unreadable.journal")
}
