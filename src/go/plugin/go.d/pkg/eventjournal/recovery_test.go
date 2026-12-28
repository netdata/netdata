// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
)

// abandonedStream returns a stream as a killed process leaves it: an archive and an active file, two rows in each.
func abandonedStream(t *testing.T, tc retentionTestCase) (dir, active string) {
	t.Helper()
	sink := tc.open(t, t.TempDir(), Policy{RotationDuration: time.Minute})
	now := time.Now()
	for i, name := range []string{"archived row 0", "archived row 1", "active row 0", "active row 1"} {
		writeObservedTestRow(t, sink, now.Add(time.Duration(i/2)*2*time.Minute+time.Duration(i)*time.Second-time.Hour), name)
	}
	require.NoError(t, sink.sync())
	require.Len(t, streamFiles(t, sink.log.ConfiguredDirectory()), 2)

	dir = copyOpenStream(t, sink.log.ConfiguredDirectory())
	rel, err := filepath.Rel(sink.log.ConfiguredDirectory(), sink.log.ActivePath())
	require.NoError(t, err)
	require.NoError(t, sink.close())
	active = filepath.Join(dir, rel)
	isActive, err := isActiveJournal(active)
	require.NoError(t, err)
	require.True(t, isActive)
	return dir, active
}

// copyOpenStream copies a stream that a writer still has open. It leaves out the lock files: Windows does not let
// anyone read a locked file, and the next writer creates them again.
func copyOpenStream(t *testing.T, dir string) string {
	t.Helper()
	copied := t.TempDir()
	require.NoError(t, filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || strings.HasSuffix(entry.Name(), ".lock") {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		target := filepath.Join(copied, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, content, 0o644)
	}))
	return copied
}

func overwriteFile(t *testing.T, path string, offset int64, content []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	_, err = f.WriteAt(content, offset)
	require.NoError(t, errors.Join(err, f.Close()))
}

// interruptAppend damages a file the way an interrupted append does: its last object is incomplete.
func interruptAppend(t *testing.T, path string) {
	t.Helper()
	const tailObjectOffset = 136
	raw := make([]byte, 8)
	f, err := os.Open(path)
	require.NoError(t, err)
	_, err = f.ReadAt(raw, tailObjectOffset)
	require.NoError(t, errors.Join(err, f.Close()))
	overwriteFile(t, path, int64(binary.LittleEndian.Uint64(raw)), make([]byte, 32))
	var damage *sdkjournal.VerificationError
	require.ErrorAs(t, sdkjournal.VerifyIndex(t.Context(), path), &damage)
}

func journalPosition(t *testing.T, path string) (head uint64, tail chainPosition, tailRealtime uint64) {
	t.Helper()
	reader, err := sdkjournal.OpenFile(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, reader.Close()) }()
	header := reader.Header()
	return header.HeadEntrySeqnum(), chainPosition{id: header.SeqnumID(), seqnum: header.TailEntrySeqnum()}, header.TailEntryRealtime()
}

// setAsideFiles returns the damaged files that left the way of the stream.
func setAsideFiles(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	for _, pattern := range []string{damagedPrefix + "*", "*" + journalSuffix + "~"} {
		found, err := filepath.Glob(filepath.Join(dir, "*", pattern))
		require.NoError(t, err)
		files = append(files, found...)
	}
	return files
}

func directoryContent(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	content := make(map[string][]byte)
	require.NoError(t, filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.Contains(entry.Name(), journalSuffix) {
			return err
		}
		content[path], err = os.ReadFile(path)
		return err
	}))
	return content
}

// A process that is killed inside an append leaves a file that no writer may extend. The stream goes on without it.
func TestOpenContinuesAfterDamagedActiveFile(t *testing.T) {
	for name, tc := range retentionModes {
		t.Run(name, func(t *testing.T) {
			dir, active := abandonedStream(t, tc)
			_, lost, lostRealtime := journalPosition(t, active)
			interruptAppend(t, active)
			// Only the damaged file knows the newest row now: a process can end before it saves the cursor.
			require.NoError(t, os.RemoveAll(filepath.Join(dir, cursorStateName)))

			sink := tc.open(t, dir, Policy{RotationDuration: time.Minute})
			// The clock went back. Unique owner realtime still continues after the damaged rows.
			writeObservedTestRow(t, sink, time.Now().Add(-2*time.Hour), "new row")
			require.NoError(t, sink.sync())

			head, tail, realtime := journalPosition(t, sink.log.ActivePath())
			assert.Equal(t, lost.id, tail.id)
			assert.Equal(t, lost.seqnum+1, head, "two rows of one sequence must not have the same number")
			if tc.uniqueOwnerRealtime {
				assert.Greater(t, realtime, lostRealtime)
			}

			writeObservedTestRow(t, sink, time.Now(), "row after rotation")
			require.NoError(t, sink.sync())
			head, tail, _ = journalPosition(t, sink.log.ActivePath())
			assert.Equal(t, lost.id, tail.id)
			assert.Equal(t, lost.seqnum+2, head)

			setAside := setAsideFiles(t, dir)
			require.Len(t, setAside, 1)
			if tc.scope == MachineRetention {
				assert.Contains(t, streamFiles(t, dir), setAside[0], "queries read the file")
				assert.True(t, strings.HasPrefix(setAside[0], strings.TrimSuffix(active, journalSuffix)+"@"))
			} else {
				assert.NotContains(t, streamFiles(t, dir), setAside[0])
				assert.ElementsMatch(t, []string{"archived row 0", "archived row 1", "new row", "row after rotation"}, streamMessages(t, dir))
			}
			require.NoError(t, sink.close())

			// The next open finds nothing to recover.
			sink = tc.open(t, dir, Policy{RotationDuration: time.Minute})
			require.NoError(t, sink.close())
			assert.Equal(t, setAside, setAsideFiles(t, dir))
		})
	}
}

func TestOpenContinuesAfterDamagedHeader(t *testing.T) {
	damages := map[string]func(t *testing.T, path string){
		"zeroed header": func(t *testing.T, path string) { overwriteFile(t, path, 0, make([]byte, 272)) },
		"empty file":    func(t *testing.T, path string) { require.NoError(t, os.Truncate(path, 0)) },
	}
	for name, tc := range retentionModes {
		for damageName, damage := range damages {
			for _, archived := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/archived=%v", name, damageName, archived), func(t *testing.T) {
					dir, path := abandonedStream(t, tc)
					if archived {
						path = streamFiles(t, dir)[0]
						if isActive, err := isActiveJournal(path); err != nil || isActive {
							path = streamFiles(t, dir)[1]
						}
					}
					damage(t, path)

					sink := tc.open(t, dir, testPolicy)
					writeObservedTestRow(t, sink, time.Now(), "new row")
					require.NoError(t, sink.sync())
					header, err := readJournalHeader(sink.log.ActivePath(), chainHeader)
					require.NoError(t, err)
					assert.EqualValues(t, stateOnline, header.state)
					require.NoError(t, sink.close())
					if tc.scope == OwnerRetention {
						setAside := 1
						if damageName == "empty file" {
							setAside = 0
						}
						assert.Len(t, setAsideFiles(t, dir), setAside)
						assert.Contains(t, streamMessages(t, dir), "new row")
					} else {
						assert.Empty(t, setAsideFiles(t, dir), "the SDK skips files without a header")
					}
				})
			}
		}
	}
}

// Cases that look like damage, but the file can be healthy. Nothing may change, so that a later open can use the file.
func TestOpenKeepsFilesThatItCannotJudge(t *testing.T) {
	refuse := func(cause error) func(*testing.T, string) {
		return func(t *testing.T, path string) {
			verify := verifyIndex
			t.Cleanup(func() { verifyIndex = verify })
			verifyIndex = func(_ context.Context, path string) error {
				return &fs.PathError{Op: "read", Path: path, Err: cause}
			}
		}
	}
	tests := map[string]struct {
		prepare func(t *testing.T, path string)
		repair  func(t *testing.T, path string)
		wantErr error
	}{
		"disk cannot read the file": {
			prepare: refuse(syscall.EIO),
			repair:  func(*testing.T, string) { verifyIndex = sdkjournal.VerifyIndex },
			wantErr: syscall.EIO,
		},
		"too many open files": {
			prepare: refuse(syscall.EMFILE),
			repair:  func(*testing.T, string) { verifyIndex = sdkjournal.VerifyIndex },
			wantErr: syscall.EMFILE,
		},
		"no space for the verification": {
			prepare: refuse(syscall.ENOSPC),
			repair:  func(*testing.T, string) { verifyIndex = sdkjournal.VerifyIndex },
			wantErr: syscall.ENOSPC,
		},
	}
	for name, tc := range retentionModes {
		for testName, test := range tests {
			t.Run(name+"/"+testName, func(t *testing.T) {
				dir, active := abandonedStream(t, tc)
				before := directoryContent(t, dir)
				test.prepare(t, active)
				_, err := openSDKSink(t.Context(), dir, testSource, testPolicy, tc.scope, newTestHost(), tc.uniqueOwnerRealtime)
				require.ErrorIs(t, err, test.wantErr)
				require.Equal(t, before, directoryContent(t, dir))

				test.repair(t, active)
				sink := tc.open(t, dir, testPolicy)
				require.NoError(t, sink.close())
				assert.ElementsMatch(t, []string{"archived row 0", "archived row 1", "active row 0", "active row 1"}, streamMessages(t, dir))
			})
		}
		t.Run(name+"/canceled", func(t *testing.T) {
			dir, active := abandonedStream(t, tc)
			before := directoryContent(t, dir)
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(func() { verifyIndex = sdkjournal.VerifyIndex })
			verifyIndex = func(ctx context.Context, path string) error {
				cancel()
				return sdkjournal.VerifyIndex(ctx, path)
			}
			_, err := openSDKSink(ctx, dir, testSource, testPolicy, tc.scope, newTestHost(), tc.uniqueOwnerRealtime)
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, before, directoryContent(t, dir), "%s", active)
		})
	}
}

func TestOpenKeepsUnreadableFile(t *testing.T) {
	if os.Geteuid() <= 0 {
		t.Skip("root reads every file, and Windows has no such mode")
	}
	for name, tc := range retentionModes {
		t.Run(name, func(t *testing.T) {
			dir, active := abandonedStream(t, tc)
			before := directoryContent(t, dir)
			require.NoError(t, os.Chmod(active, 0))
			sink, err := openSDKSink(t.Context(), dir, testSource, testPolicy, tc.scope, newTestHost(), tc.uniqueOwnerRealtime)
			require.NoError(t, os.Chmod(active, 0o644))
			if sink != nil {
				require.NoError(t, sink.close())
			}
			require.ErrorIs(t, err, fs.ErrPermission)
			assert.False(t, IsStorageFailure(err))
			assert.Equal(t, before, directoryContent(t, dir))
			sink = tc.open(t, dir, testPolicy)
			require.NoError(t, sink.close())
			assert.Contains(t, streamMessages(t, dir), "active row 0")
		})
	}
}

// A downgrade can meet files with a feature that this version does not know.
func TestOpenDoesNotCallNewerFormatDamaged(t *testing.T) {
	const incompatibleFlagsOffset = 12
	for name, tc := range retentionModes {
		t.Run(name, func(t *testing.T) {
			dir, active := abandonedStream(t, tc)
			overwriteFile(t, active, incompatibleFlagsOffset+3, []byte{0x80})
			content, err := os.ReadFile(active)
			require.NoError(t, err)

			sink, err := openSDKSink(t.Context(), dir, testSource, testPolicy, tc.scope, newTestHost(), tc.uniqueOwnerRealtime)
			if tc.scope == OwnerRetention {
				require.ErrorIs(t, err, sdkjournal.ErrUnsupportedJournal)
				assert.Empty(t, setAsideFiles(t, dir))
				after, err := os.ReadFile(active)
				require.NoError(t, err)
				assert.True(t, bytes.Equal(content, after))
				return
			}
			// The SDK itself replaces a file that it cannot extend. It keeps the content.
			require.NoError(t, err)
			require.NoError(t, sink.close())
			setAside := setAsideFiles(t, dir)
			require.Len(t, setAside, 1)
			after, err := os.ReadFile(setAside[0])
			require.NoError(t, err)
			assert.True(t, bytes.Equal(content, after))
		})
	}
}

func newTestDamagedFiles(policy Policy) (*damagedFiles, *bytes.Buffer) {
	var log bytes.Buffer
	files := newDamagedFiles(OwnerRetention, policy)
	files.log = logger.NewWithWriter(&log)
	return files, &log
}

func machineFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, newTestHost().MachineID().String()))
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestDamagedFilesKeepOnlyTheNewest(t *testing.T) {
	dir, paths := writeTestStreamFiles(t, "first.journal", "second.journal", "current.journal", "damaged-by.hand")
	files, log := newTestDamagedFiles(Policy{})
	require.NoError(t, files.setAside(paths[0], errors.New("bad index")))
	assert.Equal(t, 1, strings.Count(log.String(), "is damaged"))
	assert.Contains(t, log.String(), "bad index")

	// The next writer of the stream finds it.
	files, _ = newTestDamagedFiles(Policy{})
	require.NoError(t, files.find(dir, "first"))
	require.Len(t, files.kept, 1)
	require.NoError(t, files.setAside(paths[1], errors.New("bad index")))
	names := machineFiles(t, dir)
	require.Len(t, names, 3)
	assert.Contains(t, names, "current.journal")
	assert.Contains(t, names, "damaged-by.hand", "not a file of the writer")
	assert.True(t, strings.HasPrefix(filepath.Base(files.kept[0].path), damagedPrefix+"second.journal."))
}

func TestDamagedFilesExpire(t *testing.T) {
	tests := map[string]struct {
		policy Policy
		maxAge time.Duration
	}{
		"no age limit":     {policy: Policy{MaxSize: 1}, maxAge: 7 * 24 * time.Hour},
		"longer age limit": {policy: Policy{MaxDuration: 90 * 24 * time.Hour}, maxAge: 7 * 24 * time.Hour},
		"short age limit":  {policy: Policy{MaxDuration: time.Hour}, maxAge: time.Hour},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			dir, paths := writeTestStreamFiles(t, "first.journal")
			files, _ := newTestDamagedFiles(test.policy)
			require.NoError(t, files.setAside(paths[0], errors.New("bad index")))
			since := files.kept[0].since

			files, _ = newTestDamagedFiles(test.policy)
			require.NoError(t, files.find(dir, "first"))
			files.expire(since.Add(test.maxAge - time.Nanosecond))
			assert.Len(t, machineFiles(t, dir), 1)
			files.expire(since.Add(test.maxAge))
			assert.Empty(t, machineFiles(t, dir))
			assert.Empty(t, files.kept)
		})
	}
}

func TestDefaultSourceRecovery(t *testing.T) {
	dir, paths := writeTestStreamFiles(t, "damaged-system.journal.1", "damaged-other.journal.1")
	sink, err := openSDKSink(t.Context(), dir, "", testPolicy, OwnerRetention, newTestHost(), false)
	require.NoError(t, err)
	require.NoError(t, sink.close())
	assert.NoFileExists(t, paths[0])
	assert.FileExists(t, paths[1])
}

func TestDamagedFilesRetryFailedDeletion(t *testing.T) {
	dir, paths := writeTestStreamFiles(t, "damaged-first.journal.1")
	files, log := newTestDamagedFiles(Policy{})
	require.NoError(t, files.find(dir, "first"))
	// No system deletes a directory that is not empty.
	require.NoError(t, os.Remove(paths[0]))
	require.NoError(t, os.MkdirAll(filepath.Join(paths[0], "content"), 0o750))
	files.expire(time.Now())
	files.expire(time.Now())
	assert.Len(t, files.kept, 1)
	assert.Equal(t, 1, strings.Count(log.String(), "cannot delete the damaged journal file"))

	require.NoError(t, os.Remove(filepath.Join(paths[0], "content")))
	files.expire(time.Now())
	assert.Empty(t, files.kept)
	assert.Empty(t, machineFiles(t, dir))
}

// A process can end between the creation of a file and its header. That file must not replace one that has rows.
func TestOwnerStreamDeletesFileWithoutContent(t *testing.T) {
	tc := retentionModes["owner"]
	for name, content := range map[string][]byte{"no space": nil, "reserved space": make([]byte, 8<<20)} {
		t.Run(name, func(t *testing.T) {
			dir, active := abandonedStream(t, tc)
			interruptAppend(t, active)
			sink := tc.open(t, dir, testPolicy)
			withRows := setAsideFiles(t, dir)
			require.Len(t, withRows, 1)
			require.NoError(t, sink.close())

			require.NoError(t, os.WriteFile(active, content, 0o600))
			sink = tc.open(t, dir, testPolicy)
			writeObservedTestRow(t, sink, time.Now(), "new row")
			assert.Equal(t, withRows, setAsideFiles(t, dir))
			require.NoError(t, sink.close())
			assert.Contains(t, streamMessages(t, dir), "new row")
		})
	}
}

// Each unclean exit can leave a damaged file. The next writer replaces the one that an earlier writer set aside.
func TestOwnerStreamKeepsOneDamagedFile(t *testing.T) {
	tc := retentionModes["owner"]
	dir, active := abandonedStream(t, tc)
	interruptAppend(t, active)
	sink := tc.open(t, dir, testPolicy)
	first := setAsideFiles(t, dir)
	require.Len(t, first, 1)
	writeObservedTestRow(t, sink, time.Now(), "row 1")
	writeObservedTestRow(t, sink, time.Now(), "row 2")
	require.NoError(t, sink.sync())
	copied := copyOpenStream(t, dir)
	require.NoError(t, sink.close())

	interruptAppend(t, filepath.Join(copied, filepath.Base(filepath.Dir(active)), filepath.Base(active)))
	sink = tc.open(t, copied, testPolicy)
	second := setAsideFiles(t, copied)
	require.Len(t, second, 1)
	assert.NotEqual(t, filepath.Base(first[0]), filepath.Base(second[0]))
	require.NoError(t, sink.close())
}

func TestSweepDeletesExpiredDamagedFile(t *testing.T) {
	tc := retentionModes["owner"]
	dir, active := abandonedStream(t, tc)
	interruptAppend(t, active)
	sink := tc.open(t, dir, testPolicy)
	require.Len(t, setAsideFiles(t, dir), 1)
	require.NoError(t, sink.sweepRetention())
	require.Len(t, setAsideFiles(t, dir), 1)
	sink.damaged.maxAge = 0
	require.NoError(t, sink.sweepRetention())
	assert.Empty(t, setAsideFiles(t, dir))
	require.NoError(t, sink.close())
}

// Machine retention counts the damaged file and deletes it before the other files.
func TestMachineRetentionDeletesDamagedFileFirst(t *testing.T) {
	tc := retentionModes["machine"]
	dir, active := abandonedStream(t, tc)
	interruptAppend(t, active)
	sink := tc.open(t, dir, testPolicy)
	writeObservedTestRow(t, sink, time.Now(), "new row")
	require.NoError(t, sink.close())
	files := streamFiles(t, dir)
	require.Len(t, files, 3)

	var size uint64
	for _, file := range files {
		if strings.HasSuffix(file, journalSuffix) {
			info, err := os.Stat(file)
			require.NoError(t, err)
			size += uint64(info.Size())
		}
	}
	sink = tc.open(t, dir, Policy{MaxSize: size, RotationSize: testPolicy.RotationSize})
	require.NoError(t, sink.close())
	assert.Empty(t, setAsideFiles(t, dir))
	assert.Subset(t, streamMessages(t, dir), []string{"new row"})
}

// Every stream has to record again after kill -9 at full write speed, wherever that interrupts an append.
func TestStreamRecordsAfterKill(t *testing.T) {
	const (
		dirEnv  = "NETDATA_TEST_EVENTJOURNAL_KILL_DIR"
		modeEnv = "NETDATA_TEST_EVENTJOURNAL_KILL_MODE"
		rounds  = 5
	)
	if dir := os.Getenv(dirEnv); dir != "" {
		sink := retentionModes[os.Getenv(modeEnv)].open(t, dir, testPolicy)
		for i := 0; ; i++ {
			writeObservedTestRow(t, sink, time.Now(), fmt.Sprintf("row %d", i))
			if i == 100 {
				fmt.Println("writing")
			}
		}
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	for name, tc := range retentionModes {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for round := range rounds {
				cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestStreamRecordsAfterKill$", "-test.timeout=30s")
				cmd.Env = append(os.Environ(), dirEnv+"="+dir, modeEnv+"="+name)
				out, err := cmd.StdoutPipe()
				require.NoError(t, err)
				require.NoError(t, cmd.Start())
				line, err := bufio.NewReader(out).ReadString('\n')
				time.Sleep(time.Duration(round) * 3 * time.Millisecond)
				require.NoError(t, cmd.Process.Kill())
				_ = cmd.Wait()
				require.NoError(t, err)
				require.Equal(t, "writing\n", line)

				sink := tc.open(t, dir, testPolicy)
				writeObservedTestRow(t, sink, time.Now(), "after kill")
				require.NoError(t, sink.sync())
				require.NoError(t, sdkjournal.VerifyIndex(t.Context(), sink.log.ActivePath()))
				require.NoError(t, sink.close())
			}
			after := 0
			for _, message := range streamMessages(t, dir) {
				if message == "after kill" {
					after++
				}
			}
			assert.Equal(t, rounds, after)
		})
	}
}

// A sharing violation can hide an active file during a restart. If the second
// process also stops uncleanly, both files can be online with the same tail.
func TestMachineRecoveryTwoActiveFiles(t *testing.T) {
	// TempDir includes the test name. Leave room for the long .journal~ name on Windows.
	for name, count := range map[string]int{"tied": 2, "ahead": 3} {
		t.Run(name, func(t *testing.T) {
			tc := retentionModes["machine"]
			dir, first := abandonedStream(t, tc)
			hidden := first + ".hidden"
			require.NoError(t, os.Rename(first, hidden))
			second := tc.open(t, dir, testPolicy)
			now := time.Now().Add(-time.Minute)
			for i := range count {
				writeObservedTestRow(t, second, now.Add(time.Duration(i)*time.Second), "later")
			}
			require.NoError(t, second.sync())
			require.NoError(t, os.Rename(hidden, first))
			rel, err := filepath.Rel(dir, second.log.ActivePath())
			require.NoError(t, err)
			copyDir := copyOpenStream(t, dir)
			require.NoError(t, second.close())
			damaged := filepath.Join(copyDir, rel)
			_, last, _ := journalPosition(t, damaged)
			interruptAppend(t, damaged)

			recovered := tc.open(t, copyDir, testPolicy)
			writeObservedTestRow(t, recovered, time.Now(), "recovered")
			require.NoError(t, recovered.sync())
			_, tail, _ := journalPosition(t, recovered.log.ActivePath())
			require.NoError(t, recovered.close())
			require.Len(t, setAsideFiles(t, copyDir), 1)
			assert.Equal(t, last.id, tail.id)
			assert.Equal(t, last.seqnum+1, tail.seqnum)
			assert.Subset(t, streamMessages(t, copyDir), []string{"active row 0", "active row 1", "recovered"})
		})
	}
}

func TestOwnerRecoveryKeepsMachineSequence(t *testing.T) {
	tc := retentionModes["owner"]
	dir, active := abandonedStream(t, tc)
	_, last, _ := journalPosition(t, active)
	// An older machine's archived chain has a higher sequence number.
	otherHost := newTestHost()
	otherHost.machineID[0] ^= 0x80
	otherDir := t.TempDir()
	other, err := openSDKSink(t.Context(), otherDir, testSource, testPolicy, OwnerRetention, otherHost, false)
	require.NoError(t, err)
	for i := range 6 {
		writeObservedTestRow(t, other, time.Now().Add(-24*time.Hour).Add(time.Duration(i)*time.Second), "older machine")
	}
	require.NoError(t, other.close())
	machine := otherHost.MachineID().String()
	require.NoError(t, os.Rename(filepath.Join(otherDir, machine), filepath.Join(dir, machine)))
	interruptAppend(t, active)
	sink := tc.open(t, dir, testPolicy)
	writeObservedTestRow(t, sink, time.Now(), "recovered")
	require.NoError(t, sink.sync())
	head, tail, _ := journalPosition(t, sink.log.ActivePath())
	require.NoError(t, sink.close())
	assert.Equal(t, last.id, tail.id)
	assert.Equal(t, last.seqnum+1, head)
}

func failedReplacement(t *testing.T, tc retentionTestCase) (string, chainPosition) {
	t.Helper()
	dir, active := abandonedStream(t, tc)
	_, last, _ := journalPosition(t, active)
	interruptAppend(t, active)
	orig := newSDKLog
	t.Cleanup(func() { newSDKLog = orig })
	newSDKLog = func(string, sdkjournal.LogConfig) (*sdkjournal.Log, error) { return nil, syscall.ENOSPC }
	_, err := openSDKSink(t.Context(), dir, testSource, testPolicy, tc.scope, newTestHost(), tc.uniqueOwnerRealtime)
	require.ErrorIs(t, err, syscall.ENOSPC)
	require.Len(t, setAsideFiles(t, dir), 1)
	newSDKLog = orig
	return dir, last
}

func TestRecoveryAfterFailedReplacement(t *testing.T) {
	for name, tc := range retentionModes {
		t.Run(name, func(t *testing.T) {
			dir, last := failedReplacement(t, tc)
			sink := tc.open(t, dir, testPolicy)
			writeObservedTestRow(t, sink, time.Now(), "after retry")
			require.NoError(t, sink.sync())
			head, tail, _ := journalPosition(t, sink.log.ActivePath())
			require.NoError(t, sink.close())
			assert.Equal(t, last.id, tail.id)
			assert.Equal(t, last.seqnum+1, head)
			if tc.scope == MachineRetention {
				// The renamed file still participates in directory queries.
				reader, err := sdkjournal.OpenDirectory(dir)
				require.NoError(t, err)
				defer func() { require.NoError(t, reader.Close()) }()
				for i, want := range []string{"archived row 0", "archived row 1", "active row 0", "active row 1", "after retry"} {
					require.NoError(t, reader.Next())
					row, err := reader.GetEntry()
					require.NoError(t, err)
					assert.EqualValues(t, i+1, row.Seqnum)
					assert.Equal(t, want, string(row.Fields["MESSAGE"]))
				}
			}
		})
	}
}

func TestOwnerCursorSurvivesInterruptedHeaderPublication(t *testing.T) {
	tc := retentionModes["unique owner realtime"]
	policy := Policy{
		MaxDuration:      24 * time.Hour,
		RotationDuration: 15 * time.Minute,
		MaxSize:          256 << 20,
		RotationSize:     32 << 20,
	}
	sink := tc.open(t, t.TempDir(), policy)
	now := time.Now().Add(-time.Minute)
	writeObservedTestRow(t, sink, now, "confirmed")
	require.NoError(t, sink.sync())
	inv, err := sink.inspectRetention()
	require.NoError(t, err)
	cursor := inv.Summary().LastJournalUsec
	require.Positive(t, cursor)
	writeObservedTestRow(t, sink, now.Add(time.Second), "interrupted")
	dir := copyOpenStream(t, sink.log.ConfiguredDirectory())
	require.NoError(t, sink.close())
	root := t.TempDir()
	jobDir := filepath.Join(root, "local")
	require.NoError(t, os.Rename(dir, jobDir))
	dir = jobDir
	path := streamFiles(t, dir)[0]
	interruptEntryCount(t, path)
	sink = tc.open(t, dir, policy)
	writeObservedTestRow(t, sink, now.Add(-time.Minute), "after clock correction")
	require.NoError(t, sink.sync())
	_, _, next := journalPosition(t, sink.log.ActivePath())
	require.NoError(t, sink.close())
	require.Greater(t, next, uint64(cursor), "the prior exclusive tail must see the new row")
	cfg := testLogsConfig(root)
	cfg.ObservedTimePaging = true
	handler := NewLogsHandler(cfg)
	payload := fmt.Sprintf(
		`{"after":%d,"before":%d,"last":10,"anchor":%d,"if_modified_since":%d,"tail":true,"data_only":true}`,
		now.Unix()-300, now.Unix()+180, cursor, cursor)
	scan := ReadWithLiveMetadata(t.Context(), rawRequest("logs", false, payload), handler.HandleRawWithFiles)
	require.Len(t, scan.Response.RawResponse["data"], 1)
}

// If the lock clears between scans, the SDK can select the damaged file
// and prune the good archive before NewLog returns.
func TestMachineRecoveryLateFile(t *testing.T) {
	if os.Geteuid() <= 0 {
		t.Skip("root reads every file, and Windows has no such mode")
	}
	tc := retentionModes["machine"]
	dir, active := abandonedStream(t, tc)
	_, last, _ := journalPosition(t, active)

	// A DATA object no longer matches the index, but opening for append alone accepts it.
	raw, err := os.ReadFile(active)
	require.NoError(t, err)
	offset := bytes.Index(raw, []byte("MESSAGE=active row 0"))
	require.Positive(t, offset)
	overwriteFile(t, active, int64(offset+len("MESSAGE=")), []byte("X"))
	require.True(t, isDamage(sdkjournal.VerifyIndex(t.Context(), active)))
	before := directoryContent(t, dir)
	require.NoError(t, os.Chmod(active, 0))
	orig := newSDKLog
	t.Cleanup(func() { newSDKLog = orig })
	newSDKLog = func(dir string, cfg sdkjournal.LogConfig) (*sdkjournal.Log, error) {
		newSDKLog = orig
		require.NoError(t, os.Chmod(active, 0o644))
		return orig(dir, cfg)
	}
	sink, err := openSDKSink(t.Context(), dir, testSource, Policy{MaxSize: 1}, tc.scope, newTestHost(), false)
	newSDKLog = orig
	if sink != nil {
		require.NoError(t, sink.close())
	}
	assert.ErrorIs(t, err, fs.ErrPermission)
	assert.Len(t, streamFiles(t, dir), 2, "retention must not run while the active file is unreadable")
	require.FileExists(t, active)
	require.NoError(t, os.Chmod(active, 0o644))
	require.Equal(t, before, directoryContent(t, dir))

	sink = tc.open(t, dir, testPolicy)
	writeObservedTestRow(t, sink, time.Now(), "new append")
	require.NoError(t, sink.sync())
	path := sink.log.ActivePath()
	require.NoError(t, sink.close())
	assert.NotEqual(t, active, path)
	require.Len(t, setAsideFiles(t, dir), 1)
	assert.NoError(t, sdkjournal.VerifyIndex(t.Context(), path))
	head, tail, _ := journalPosition(t, path)
	assert.Equal(t, last.id, tail.id)
	assert.Equal(t, last.seqnum+1, head)
	assert.Contains(t, streamMessages(t, dir), "archived row 0")
}

// A file may also become unreadable only during the SDK scan. The new
// file must follow the last verified entry even when the SDK cannot see it.
func TestMachineRecoveryHiddenAfterScan(t *testing.T) {
	tc := retentionModes["machine"]
	dir, active := abandonedStream(t, tc)
	_, last, _ := journalPosition(t, active)
	orig := newSDKLog
	t.Cleanup(func() { newSDKLog = orig })
	newSDKLog = func(dir string, cfg sdkjournal.LogConfig) (*sdkjournal.Log, error) {
		newSDKLog = orig
		hidden := active + ".hidden"
		require.NoError(t, os.Rename(active, hidden))
		log, err := orig(dir, cfg)
		require.NoError(t, os.Rename(hidden, active))
		return log, err
	}
	sink := tc.open(t, dir, testPolicy)
	writeObservedTestRow(t, sink, time.Now(), "new append")
	require.NoError(t, sink.sync())
	head, tail, _ := journalPosition(t, sink.log.ActivePath())
	require.NoError(t, sink.close())
	assert.Equal(t, last.id, tail.id)
	assert.Equal(t, last.seqnum+1, head)
	assert.Subset(t, streamMessages(t, dir), []string{"active row 1", "new append"})
}

func TestOwnerRecoveryMissingInventory(t *testing.T) {
	for name, tc := range retentionModes {
		if tc.scope != OwnerRetention {
			continue
		}
		t.Run(name, func(t *testing.T) {
			dir, active := abandonedStream(t, tc)
			_, last, _ := journalPosition(t, active)
			interruptEntryCount(t, active)
			sink := tc.open(t, dir, testPolicy)
			writeObservedTestRow(t, sink, time.Now(), "new append")
			require.NoError(t, sink.sync())
			head, tail, _ := journalPosition(t, sink.log.ActivePath())
			require.NoError(t, sink.close())
			assert.Equal(t, last.id, tail.id)
			assert.Equal(t, last.seqnum+1, head)
		})
	}
}

func interruptEntryCount(t *testing.T, path string) {
	t.Helper()
	// The writer publishes the new array count before the final n_entries store.
	const nEntriesOffset = 152
	overwriteFile(t, path, nEntriesOffset, binary.LittleEndian.AppendUint64(nil, 1))
	_, damage, err := inspectRecoveredStream(t.Context(), filepath.Dir(filepath.Dir(path)), testSource)
	require.NoError(t, err)
	require.NotNil(t, damage)
}
