// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

func TestScan_TimeLimitsReadTheSameEntries(t *testing.T) {
	dir, files := scanTestStream(t)
	type row struct {
		message string
		at      uint64
	}
	scan := func(from, to uint64, newest bool) (rows []row) {
		cfg := ScanConfig{
			Dir:         dir,
			FromUsec:    from,
			ToUsec:      to,
			NewestFirst: newest,
		}
		for entry, err := range Scan(t.Context(), cfg) {
			require.NoError(t, err)
			require.NoError(t, entry.Fields(func(name, value []byte) error {
				if string(name) == "MESSAGE" {
					rows = append(rows, row{string(value), entry.JournalUsec()})
				}
				return nil
			}))
		}
		return rows
	}

	all := scan(0, 0, false) // reads every file
	require.Len(t, all, 9)
	require.Len(t, files, 7)
	for i, path := range files {
		header, err := readJournalHeader(path, chainHeader)
		require.NoError(t, err)
		require.Equal(t, i == len(files)-1, header.state == stateOnline, "only the last file is active")
	}
	limits := []uint64{0}
	for _, entry := range all {
		limits = append(limits, entry.at-1, entry.at, entry.at+1)
	}
	for _, newest := range []bool{false, true} {
		for _, from := range limits {
			for _, to := range limits {
				var want []row
				for _, r := range all {
					if r.at >= from && (to == 0 || r.at <= to) {
						want = append(want, r)
					}
				}
				if newest {
					slices.Reverse(want)
				}
				assert.Equal(t, want, scan(from, to, newest), "from %d to %d, newest first %v", from, to, newest)
			}
		}
	}
}

func TestScan_FilesAfterToUsec(t *testing.T) {
	dir, files := scanTestStream(t)
	last := files[len(files)-1]
	header, err := readJournalHeader(last, chainHeader)
	require.NoError(t, err)
	require.NoError(t, os.Truncate(last, 4096)) // the header is intact, the entries are gone

	read := func(to uint64) error {
		for _, err := range Scan(t.Context(), ScanConfig{
			Dir:    dir,
			ToUsec: to,
		}) {
			if err != nil {
				return err
			}
		}
		return nil
	}
	assert.NoError(t, read(header.headRealtime-1), "a file that starts later is not opened")
	assert.ErrorContains(t, read(header.headRealtime), filepath.Base(last))
}

func TestScan_FilesBeforeFromUsec(t *testing.T) {
	const (
		stateOffset        = 16
		headRealtimeOffset = 184
		tailRealtimeOffset = 192
	)
	uint64Bytes := func(v uint64) []byte { return binary.LittleEndian.AppendUint64(nil, v) }
	// Without its objects a file cannot be read, but its header is intact.
	damage := func(t *testing.T, path string) { require.NoError(t, os.Truncate(path, 4096)) }

	tests := map[string]struct {
		change  func(t *testing.T, path string, header journalHeader)
		from    func(header journalHeader) uint64
		wantErr bool
	}{
		"damage in a file that ends before the start is not read": {
			change: func(t *testing.T, path string, _ journalHeader) { damage(t, path) },
			from:   func(header journalHeader) uint64 { return header.tailRealtime + 1 },
		},
		"damage in a file that ends at the start is an error": {
			change:  func(t *testing.T, path string, _ journalHeader) { damage(t, path) },
			from:    func(header journalHeader) uint64 { return header.tailRealtime },
			wantErr: true,
		},
		"a file that is not archived can get entries after its header": {
			change: func(t *testing.T, path string, header journalHeader) {
				overwriteFile(t, path, stateOffset, []byte{stateOnline})
				overwriteFile(t, path, tailRealtimeOffset, uint64Bytes(header.headRealtime))
			},
			from: func(header journalHeader) uint64 { return header.headRealtime + 1 },
		},
		"an end before the first entry cannot be right": {
			change: func(t *testing.T, path string, header journalHeader) {
				overwriteFile(t, path, tailRealtimeOffset, uint64Bytes(header.headRealtime-1))
			},
			from: func(header journalHeader) uint64 { return header.headRealtime },
		},
		"no first entry": {
			change: func(t *testing.T, path string, _ journalHeader) {
				overwriteFile(t, path, headRealtimeOffset, uint64Bytes(0))
				damage(t, path)
			},
			from:    func(header journalHeader) uint64 { return header.tailRealtime + 1 },
			wantErr: true,
		},
		"an active file with entries is not empty": {
			change: func(t *testing.T, path string, _ journalHeader) {
				overwriteFile(t, path, stateOffset, []byte{stateOnline})
				overwriteFile(t, path, headRealtimeOffset, uint64Bytes(0))
				damage(t, path)
			},
			from:    func(header journalHeader) uint64 { return header.tailRealtime + 1 },
			wantErr: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			dir, files := scanTestStream(t)
			first := files[0]
			header, err := readJournalHeader(first, chainHeader)
			require.NoError(t, err)
			require.EqualValues(t, stateArchived, header.state)
			require.Less(t, header.headRealtime, header.tailRealtime)
			from := test.from(header)
			want := 0
			for _, err := range Scan(t.Context(), ScanConfig{Dir: dir, FromUsec: from}) {
				require.NoError(t, err)
				want++
			}

			test.change(t, first, header)

			for _, newest := range []bool{false, true} {
				got := 0
				var scanErr error
				for _, err := range Scan(t.Context(), ScanConfig{Dir: dir, FromUsec: from, NewestFirst: newest}) {
					if err != nil {
						scanErr = err
						break
					}
					got++
				}
				if test.wantErr {
					assert.ErrorContains(t, scanErr, filepath.Base(first))
					continue
				}
				require.NoError(t, scanErr)
				assert.Equal(t, want, got)
			}
		})
	}
}

// scanTestStream returns a stream of nine entries that its writer did not close, and its files, oldest first. Two
// entries were written late: they follow the entry before them by one microsecond, in a file of their own.
func scanTestStream(t *testing.T) (dir string, files []string) {
	t.Helper()
	dir = t.TempDir()
	start := time.Now().Add(-2 * time.Hour).UnixMicro()
	policy := testPolicy
	policy.MaxDuration = 24 * time.Hour
	policy.RotationDuration = 10 * time.Minute
	writer, err := OpenWriter(t.Context(), WriterConfig[*testEvent]{
		Dir:                 dir,
		Source:              testSource,
		Policy:              policy,
		UniqueOwnerRealtime: true,
		Host:                newTestHost(),
		Encoder:             inventoryTestEncoder{},
	})
	require.NoError(t, err)
	require.NoError(t, writer.Start())
	for i, minute := range []int64{0, 1, 20, 21, 40, 22, 41, 60, 80} {
		require.NoError(t, writer.Write(&testEvent{message: string(rune('a' + i)), kind: "red", realtime: start + minute*60e6}))
	}
	require.NoError(t, writer.Flush())
	open := dir
	dir = copyOpenStream(t, open)
	require.NoError(t, writer.Close())
	files, err = scanPaths(dir)
	require.NoError(t, err)
	heads := make(map[string]uint64)
	for _, path := range files {
		header, err := readJournalHeader(path, chainHeader)
		require.NoError(t, err)
		heads[path] = header.headRealtime
	}
	slices.SortFunc(files, func(a, b string) int { return cmp.Compare(heads[a], heads[b]) })
	return dir, files
}

// Another goroutine can add the first entry of the active file at any time during a scan.
func TestScan_FirstEntryDuringScan(t *testing.T) {
	want := map[bool][][]string{
		false: {{"a", "b"}, {"a", "b", "c"}},
		true:  {{"b", "a"}, {"c", "b", "a"}},
	}
	for _, newest := range []bool{false, true} {
		t.Run(fmt.Sprintf("newest first %v", newest), func(t *testing.T) {
			written := true
			for step := 1; written; step++ { // each step of the scan that checks the context
				dir := t.TempDir()
				open := func() *Writer[*testEvent] {
					policy := testPolicy
					policy.MaxDuration = 24 * time.Hour
					writer, err := OpenWriter(t.Context(), WriterConfig[*testEvent]{
						Dir:                 dir,
						Source:              testSource,
						Policy:              policy,
						UniqueOwnerRealtime: true,
						Host:                newTestHost(),
						Encoder:             inventoryTestEncoder{},
					})
					require.NoError(t, err)
					require.NoError(t, writer.Start())
					return writer
				}
				start := time.Now().Add(-time.Hour).UnixMicro()
				writer := open()
				require.NoError(t, writer.Write(&testEvent{message: "a", kind: "red", realtime: start}))
				require.NoError(t, writer.Write(&testEvent{message: "b", kind: "red", realtime: start + 1}))
				require.NoError(t, writer.Close())
				writer = open()

				written = false
				ctx := &stepContext{Context: t.Context(), step: step, do: func() {
					written = true
					require.NoError(t, writer.Write(&testEvent{message: "c", kind: "red", realtime: start + 2}))
					require.NoError(t, writer.Flush())
				}}
				var got []string
				for entry, err := range Scan(ctx, ScanConfig{
					Dir:         dir,
					Matches:     []FieldMatch{{"EVENT_KIND", "red"}},
					FromUsec:    uint64(start),
					NewestFirst: newest,
				}) {
					require.NoError(t, err, "step %d", step)
					require.NoError(t, entry.Fields(func(name, value []byte) error {
						if string(name) == "MESSAGE" {
							got = append(got, string(value))
						}
						return nil
					}))
				}
				require.NoError(t, writer.Close())
				assert.Contains(t, want[newest], got, "step %d", step)
			}
		})
	}
}

// stepContext calls do when its error is checked for the given time.
type stepContext struct {
	context.Context
	step int
	do   func()
}

func (c *stepContext) Err() error {
	if c.step--; c.step == 0 {
		c.do()
	}
	return c.Context.Err()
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
