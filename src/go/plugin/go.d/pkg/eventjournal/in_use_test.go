// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	_ "unsafe" // go:linkname

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
)

var errTestRefused = errors.New("refused")

// newTestInUseFiles treats errTestRefused as the system's refusal and a failed rename as blocked by renameBlocked.
func newTestInUseFiles(renameBlocked bool) (*inUseFiles, *bytes.Buffer) {
	var log bytes.Buffer
	files := newInUseFiles()
	files.log = logger.NewWithWriter(&log)
	files.mayBeInUse = func(err error) bool { return errors.Is(err, errTestRefused) }
	files.isInUse = func(error) bool { return renameBlocked }
	return files, &log
}

func refuseRemoval(path string) error {
	return &fs.PathError{Op: "remove", Path: path, Err: errTestRefused}
}

func writeTestStreamFiles(t *testing.T, names ...string) (dir string, paths []string) {
	t.Helper()
	dir = t.TempDir()
	machine := filepath.Join(dir, newTestHost().MachineID().String())
	require.NoError(t, os.Mkdir(machine, 0o750))
	for _, name := range names {
		path := filepath.Join(machine, name)
		require.NoError(t, os.WriteFile(path, []byte(name), 0o640))
		paths = append(paths, path)
	}
	return dir, paths
}

func TestInUseFilesLeaveTheStreamAndAreDeletedLater(t *testing.T) {
	_, paths := writeTestStreamFiles(t, "first.journal", "second.journal", "current.journal")
	files, _ := newTestInUseFiles(false)

	setAside, err := files.enforce(func() error {
		for _, path := range paths[:2] {
			if _, err := os.Stat(path); err == nil {
				return errors.Join(fmt.Errorf("retention: %w", refuseRemoval(path)))
			}
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2, setAside)
	assert.True(t, files.pending())

	journals, err := filepath.Glob(filepath.Join(filepath.Dir(paths[0]), "*.journal"))
	require.NoError(t, err)
	assert.Equal(t, paths[2:], journals, "files in use leave the stream")

	require.NoError(t, files.sweep(time.Now()))
	assert.False(t, files.pending())
	entries, err := os.ReadDir(filepath.Dir(paths[0]))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "files set aside are deleted")
}

func TestInUseFilesKeepOtherErrors(t *testing.T) {
	_, paths := writeTestStreamFiles(t, "old.journal")
	other := errors.New("input/output error")
	tests := map[string]error{
		"another reason":     &fs.PathError{Op: "remove", Path: paths[0], Err: other},
		"another operation":  &fs.PathError{Op: "open", Path: paths[0], Err: errTestRefused},
		"with another error": errors.Join(refuseRemoval(paths[0]), other),
		// The rename of a missing file fails, too.
		"no permission": refuseRemoval(filepath.Join(filepath.Dir(paths[0]), "missing.journal")),
	}
	for name, failure := range tests {
		t.Run(name, func(t *testing.T) {
			files, _ := newTestInUseFiles(false)
			setAside, err := files.enforce(func() error { return failure })
			assert.Same(t, failure, err)
			assert.Zero(t, setAside)
			assert.False(t, files.pending())
			assert.FileExists(t, paths[0])
		})
	}
}

func TestInUseFilesLogFilesThatStayInUse(t *testing.T) {
	files, log := newTestInUseFiles(true)
	path := filepath.Join(t.TempDir(), "blocked.journal") // A missing file cannot be renamed.
	warnings := func() int { return strings.Count(log.String(), "blocked.journal") }
	pass := func(now time.Time) {
		t.Helper()
		require.NoError(t, files.sweep(now))
		setAside, err := files.enforce(func() error { return refuseRemoval(path) })
		require.NoError(t, err, "a file in use does not stop recording")
		require.Zero(t, setAside)
		require.True(t, files.pending())
	}

	start := time.Now()
	pass(start)
	pass(start.Add(inUseWarnAfter / 2))
	assert.Zero(t, warnings(), "a query may still read the file")
	for i := range 5 {
		pass(start.Add(2*inUseWarnAfter + time.Duration(i)*inUseRetryInterval))
	}
	assert.Equal(t, 1, warnings())

	require.NoError(t, files.sweep(start.Add(3*inUseWarnAfter)))
	assert.False(t, files.pending(), "the last pass deleted the file")
}

func TestInUseFilesFindEarlierFiles(t *testing.T) {
	for name, tc := range map[string]struct {
		scope RetentionScope
		old   string
	}{
		"owner":    {scope: OwnerRetention, old: "old.journal"},
		"machine":  {scope: MachineRetention, old: "old@00112233445566778899aabbccddeeff-0000000000000001-0006635329fac680.journal"},
		"disposed": {scope: MachineRetention, old: "old@00112233445566778899aabbccddeeff-1-2@3-4.journal~"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, paths := writeTestStreamFiles(t, tc.old, "current.journal", "deleted-notes")
			files, _ := newTestInUseFiles(false)
			require.Equal(t, refusalSetAside, files.resolve(refuseRemoval(paths[0])))
			next, _ := newTestInUseFiles(false)
			require.NoError(t, next.find(dir, "old", tc.scope))
			require.Len(t, next.setAside, 1)
			require.NoError(t, next.deleteSetAside())
			assert.ElementsMatch(t, []string{"current.journal", "deleted-notes"}, machineFiles(t, dir))
		})
	}
}

type retentionTestCase struct {
	scope               RetentionScope
	uniqueOwnerRealtime bool
	policy              Policy
}

func (tc retentionTestCase) open(t *testing.T, dir string, policy Policy) *sdkSink {
	t.Helper()
	sink, err := openSDKSink(t.Context(), dir, testSource, policy, tc.scope, newTestHost(), tc.uniqueOwnerRealtime)
	require.NoError(t, err)
	return sink
}

var retentionModes = map[string]retentionTestCase{
	"owner":                 {scope: OwnerRetention},
	"unique owner realtime": {scope: OwnerRetention, uniqueOwnerRealtime: true},
	"machine":               {scope: MachineRetention},
}

// Every case rotates each minute of row time, so rows that are further apart have their own files.
func forEachRetention(t *testing.T, run func(*testing.T, retentionTestCase)) {
	limits := map[string]Policy{
		"size": {MaxSize: 1, RotationDuration: time.Minute}, // Only the active file may exceed the size limit.
		"age":  {MaxDuration: time.Hour, RotationDuration: time.Minute},
	}
	for modeName, tc := range retentionModes {
		for limitName, policy := range limits {
			t.Run(modeName+"/"+limitName, func(t *testing.T) {
				tc.policy = policy
				run(t, tc)
			})
		}
	}
}

// filesInUse are files that the system may refuse to delete until close.
type filesInUse interface {
	open(t *testing.T, path string)
	close(t *testing.T)
}

// forEachUse runs with files that a reader has mapped, which only some Windows versions refuse to delete, and with files
// that every system refuses to delete.
func forEachUse(t *testing.T, run func(*testing.T, retentionTestCase, string, filesInUse)) {
	t.Run("mapped", func(t *testing.T) {
		forEachRetention(t, func(t *testing.T, tc retentionTestCase) { run(t, tc, t.TempDir(), newMappedFiles(t)) })
	})
	t.Run("refused", func(t *testing.T) {
		forEachRetention(t, func(t *testing.T, tc retentionTestCase) {
			if tc.scope == MachineRetention && tc.policy.MaxDuration > 0 {
				t.Skip("refuseArchive needs a limit that deletes every archive; both limits share their deletion code")
			}
			run(t, tc, t.TempDir(), newRefusedFiles(t))
		})
	})
}

// refusedFiles makes every deletion of a stream file fail until close and allows its rename, as Windows can do for
// mapped files. The journal SDK runs its real retention.
type refusedFiles struct {
	refusing bool
	refusals int
	archive  string // replaced by refuseArchive
}

// Owner retention deletes files with this variable of the journal SDK.
//
//go:linkname removeRootRetentionFile github.com/netdata/systemd-journal-sdk/go/journal.removeRootRetentionFile
var removeRootRetentionFile func(path string) error

func newRefusedFiles(t *testing.T) *refusedFiles {
	files := &refusedFiles{refusing: true}
	oldRules, oldRemove, oldNewLog := systemDeletion, removeRootRetentionFile, newSDKLog
	t.Cleanup(func() { systemDeletion, removeRootRetentionFile, newSDKLog = oldRules, oldRemove, oldNewLog })

	systemDeletion = deletionRules{
		refusesInUse: true,
		remove:       files.remove,
		mayBeInUse: func(error) bool {
			require.NoError(t, files.restoreArchive())
			return true
		},
		isInUse: func(error) bool { return false },
	}
	removeRootRetentionFile = files.remove
	newSDKLog = func(dir string, cfg sdkjournal.LogConfig) (*sdkjournal.Log, error) {
		if !cfg.RootRetention && cfg.RetentionPolicy.MaxBytes != nil {
			cfg.ArtifactSizer = sdkjournal.LogArtifactSizeFunc(files.refuseArchive)
		}
		return sdkjournal.NewLog(dir, cfg)
	}
	return files
}

func (f *refusedFiles) open(*testing.T, string) {}

func (f *refusedFiles) close(t *testing.T) {
	t.Helper()
	require.NotZero(t, f.refusals, "retention met no refusal")
	f.refusing = false
}

func (f *refusedFiles) remove(path string) error {
	if f.refusing {
		f.refusals++
		return refuseRemoval(path)
	}
	return os.Remove(path)
}

// refuseArchive replaces an archive with a directory that is not empty, which no system deletes. Machine retention
// deletes files with os.Remove and asks for the size of their artifacts right before. The journal SDK also asks before
// it creates the active file, and then retention does not follow.
func (f *refusedFiles) refuseArchive(path string) (uint64, error) {
	if !f.refusing || f.archive != "" {
		return 0, nil
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(path), "*.journal"))
	if err != nil {
		return 0, err
	}
	hasActive := false
	for _, file := range files {
		active, err := isActiveJournal(file)
		if err != nil || active && file == path {
			return 0, err
		}
		hasActive = hasActive || active
	}
	if !hasActive {
		return 0, nil
	}
	f.refusals++
	f.archive = path
	dir := path + ".refused"
	return 0, errors.Join(os.Mkdir(dir, 0o750), os.Rename(path, filepath.Join(dir, "archive")), os.Rename(dir, path))
}

func (f *refusedFiles) restoreArchive() error {
	if f.archive == "" {
		return nil
	}
	path, dir := f.archive, f.archive+".refused"
	f.archive = ""
	return errors.Join(os.Rename(path, dir), os.Rename(filepath.Join(dir, "archive"), path), os.Remove(dir))
}

func isActiveJournal(path string) (bool, error) {
	const stateOnline = 1
	reader, err := sdkjournal.OpenFile(path)
	if err != nil {
		return false, err
	}
	return reader.Header().State() == stateOnline, reader.Close()
}

// mappedFiles keeps files open the way a Function query does.
type mappedFiles struct{ readers []*sdkjournal.Reader }

func newMappedFiles(t *testing.T) *mappedFiles {
	files := &mappedFiles{}
	t.Cleanup(func() { files.close(t) })
	return files
}

func (f *mappedFiles) open(t *testing.T, path string) {
	t.Helper()
	reader, err := sdkjournal.OpenFile(path)
	require.NoError(t, err)
	f.readers = append(f.readers, reader)
	stats := reader.AccessStats()
	require.Equal(t, sdkjournal.ReaderAccessMmap, stats.SelectedAccessMode)
	require.NotZero(t, stats.ActiveWindows)
}

func (f *mappedFiles) close(t *testing.T) {
	t.Helper()
	for _, reader := range f.readers {
		require.NoError(t, reader.Close())
	}
	f.readers = nil
}

func streamFiles(t *testing.T, dir string) []string {
	t.Helper()
	files, err := sdkjournal.DirectoryFiles(dir)
	require.NoError(t, err)
	return files
}

func streamMessages(t *testing.T, dir string) []string {
	t.Helper()
	var messages []string
	for _, file := range streamFiles(t, dir) {
		reader, err := sdkjournal.OpenFile(file)
		require.NoError(t, err)
		for reader.Next() == nil {
			row, err := reader.GetEntry()
			require.NoError(t, err)
			messages = append(messages, string(row.Fields["MESSAGE"]))
		}
		require.NoError(t, reader.Close())
	}
	return messages
}

// requireOnlyStreamFiles fails if a machine directory still holds a file that was set aside.
func requireOnlyStreamFiles(t *testing.T, dir string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*", "*"))
	require.NoError(t, err)
	require.ElementsMatch(t, streamFiles(t, dir), files)
}

func writeExpiredRows(t *testing.T, sink *sdkSink, afterRow func()) {
	t.Helper()
	expired := time.Now().Add(-3 * time.Hour)
	for i := range 4 {
		writeObservedTestRow(t, sink, expired.Add(time.Duration(i)*2*time.Minute), fmt.Sprintf("expired row %d", i))
		require.NoError(t, sink.sync())
		afterRow()
	}
}

func requireNoExpiredRows(t *testing.T, dir string) {
	t.Helper()
	messages := streamMessages(t, dir)
	// The machine mode names its first file by the time it was created, so that file is not past the age limit.
	for i := 1; i < 4; i++ {
		require.NotContains(t, messages, fmt.Sprintf("expired row %d", i), "retention removes mapped files")
	}
}

// requireEvictedRows checks the count since the last call. Only the unique owner realtime mode counts evictions.
func requireEvictedRows(t *testing.T, sink *sdkSink, tc retentionTestCase, want int) {
	t.Helper()
	if !tc.uniqueOwnerRealtime {
		return
	}
	inventory, err := sink.inspectRetention()
	require.NoError(t, err)
	require.EqualValues(t, want, inventory.EvictedRows)
	require.False(t, inventory.ContinuityLost)
}

// A Function query keeps the files it reads mapped, and Windows can refuse to delete a mapped file. The worker stops the
// stream at the first error. Every write mode has its own deletion path.
func TestRetentionRemovesFilesMappedByReaders(t *testing.T) {
	forEachUse(t, func(t *testing.T, tc retentionTestCase, dir string, readers filesInUse) {
		sink := tc.open(t, dir, tc.policy)
		writeExpiredRows(t, sink, func() {
			readers.open(t, sink.log.ActivePath())
			require.NoError(t, sink.sweepRetention())
		})
		writeObservedTestRow(t, sink, time.Now(), "current row")
		require.NoError(t, sink.sweepRetention())
		require.Contains(t, streamMessages(t, dir), "current row")
		requireNoExpiredRows(t, dir)
		requireEvictedRows(t, sink, tc, 4)

		readers.open(t, sink.log.ActivePath())
		require.NoError(t, sink.close())
		sink = tc.open(t, dir, tc.policy)
		writeObservedTestRow(t, sink, time.Now(), "row after reopening")
		require.Contains(t, streamMessages(t, dir), "row after reopening")

		readers.close(t)
		require.NoError(t, sink.sweepRetention())
		require.False(t, sink.filesInUse())
		requireOnlyStreamFiles(t, dir)
		require.NoError(t, sink.close())
	})
}

func TestOpenRemovesFilesMappedByReaders(t *testing.T) {
	forEachUse(t, func(t *testing.T, tc retentionTestCase, dir string, readers filesInUse) {
		sink := tc.open(t, dir, Policy{RotationDuration: time.Minute})
		writeExpiredRows(t, sink, func() {})
		require.NoError(t, sink.close())

		for _, file := range streamFiles(t, dir) {
			readers.open(t, file)
		}
		sink = tc.open(t, dir, tc.policy)
		requireNoExpiredRows(t, dir)
		requireEvictedRows(t, sink, tc, 4)
		writeObservedTestRow(t, sink, time.Now(), "current row")
		require.Contains(t, streamMessages(t, dir), "current row")
		require.NoError(t, sink.close())

		// The next writer deletes what this one could not.
		readers.close(t)
		sink = tc.open(t, dir, tc.policy)
		requireOnlyStreamFiles(t, dir)
		require.NoError(t, sink.close())
	})
}

func TestStreamReplacesEmptyFileMappedByReader(t *testing.T) {
	for name, scope := range map[string]RetentionScope{"owner": OwnerRetention, "machine": MachineRetention} {
		t.Run(name, func(t *testing.T) {
			tc := retentionTestCase{scope: scope}
			dir := t.TempDir()
			sink := tc.open(t, dir, testPolicy)
			readers := newMappedFiles(t)
			readers.open(t, sink.log.ActivePath())

			// A process that stops without closing the stream leaves an empty active file.
			crashed := t.TempDir()
			path, err := filepath.Rel(dir, sink.log.ActivePath())
			require.NoError(t, err)
			path = filepath.Join(crashed, path)
			content, err := os.ReadFile(sink.log.ActivePath())
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
			require.NoError(t, os.WriteFile(path, content, 0o640))
			readers.open(t, path)
			require.NoError(t, sink.close())

			for _, dir := range []string{dir, crashed} {
				sink := tc.open(t, dir, testPolicy)
				writeObservedTestRow(t, sink, time.Now(), "current row")
				require.Equal(t, []string{"current row"}, streamMessages(t, dir))
				require.NoError(t, sink.close())
			}
		})
	}
}

// Only the files that queries hold are on disk beyond the limit, however much is written meanwhile.
func TestFilesInUseBoundTheSizeOverLimit(t *testing.T) {
	const rowSize = 256 * bytesPerKB
	policy := Policy{MaxSize: 30 * bytesPerMB, RotationSize: 5 * bytesPerMB}
	message := strings.Repeat("x", rowSize)
	for name, tc := range retentionModes {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			readers := newMappedFiles(t)
			sink := tc.open(t, dir, policy)
			start, rowsAtLimit := time.Now(), int(policy.MaxSize/rowSize)
			for i := range 5 * rowsAtLimit {
				writeObservedTestRow(t, sink, start.Add(time.Duration(i)*time.Millisecond), fmt.Sprint(i, message))
				if i == 0 || i == rowsAtLimit { // two queries, each in its own file
					readers.open(t, sink.log.ActivePath())
				}
			}
			all, err := filepath.Glob(filepath.Join(dir, "*", "*"))
			require.NoError(t, err)
			stream := streamFiles(t, dir)
			filesAtLimit := int(policy.MaxSize / policy.RotationSize)
			assert.LessOrEqual(t, len(stream), filesAtLimit+1, "files at the limit and the active file")
			assert.LessOrEqual(t, len(all)-len(stream), len(readers.readers))

			readers.close(t)
			require.NoError(t, sink.close())
			requireOnlyStreamFiles(t, dir)
		})
	}
}
