// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRetireEmptyStream(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stream")
	writer := openRetirementWriter(t, dir)
	const ownerFile = "policy.json"
	policyPath := filepath.Join(dir, ownerFile)
	require.NoError(t, os.WriteFile(policyPath, []byte("policy"), 0o600))

	retired, err := RetireEmptyStream(dir, ownerFile)
	assert.ErrorIs(t, err, ErrStreamBusy)
	assert.False(t, retired)
	assert.FileExists(t, policyPath)
	require.NoError(t, writer.Close())

	require.NoError(t, os.WriteFile(filepath.Join(dir, cursorStateName), []byte("123\n"), 0o600))
	retired, err = RetireEmptyStream(dir, ownerFile)
	require.NoError(t, err)
	assert.True(t, retired)
	assert.NoDirExists(t, dir)

	retired, err = RetireEmptyStream(dir, ownerFile)
	require.NoError(t, err)
	assert.True(t, retired)
	require.NoError(t, openRetirementWriter(t, dir).Close())
}

func TestRetirePreservesRemainingFiles(t *testing.T) {
	machineDir := newTestHost().MachineID().String()
	for name, extraFile := range map[string]string{
		"held":            filepath.Join(machineDir, setAsidePrefix+testSource+journalSuffix+".123"),
		"damaged":         filepath.Join(machineDir, damagedPrefix+testSource+journalSuffix+".123"),
		"source prefix":   filepath.Join(machineDir, testSource+"-unowned"+journalSuffix),
		"other machine":   filepath.Join("unowned", testSource+journalSuffix),
		"other root file": streamLockName + "-unowned",
		"other policy":    "policy.json.unowned",
		"retained row":    "",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writer := openRetirementWriter(t, dir)
			if extraFile == "" {
				require.NoError(t, writer.Write(newTestEvent("retained")))
			}
			require.NoError(t, writer.Close())

			const ownerFile = "policy.json"
			policyPath := filepath.Join(dir, ownerFile)
			require.NoError(t, os.WriteFile(policyPath, []byte("policy"), 0o600))
			if extraFile != "" {
				path := filepath.Join(dir, extraFile)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
				require.NoError(t, os.WriteFile(path, []byte("preserve"), 0o600))
			}
			before := retirementContents(t, dir)
			retired, err := RetireEmptyStream(dir, ownerFile)
			require.NoError(t, err)
			assert.False(t, retired)
			assert.Equal(t, before, retirementContents(t, dir))
		})
	}
}

func openRetirementWriter(t *testing.T, dir string) *Writer[*testEvent] {
	t.Helper()
	writer, err := OpenWriter(t.Context(), WriterConfig[*testEvent]{
		Dir:     dir,
		Source:  testSource,
		Host:    newTestHost(),
		Encoder: testEncoder{},
	})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, writer.Close()) })
	require.NoError(t, writer.Start())
	return writer
}

func retirementContents(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	contents := make(map[string][]byte)
	require.NoError(t, filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			contents[path] = nil
			return nil
		}
		contents[path], err = os.ReadFile(path)
		return err
	}))
	return contents
}
