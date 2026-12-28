// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"runtime"
	"syscall"
	"testing"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/assert"
)

func TestIsStorageFailure(t *testing.T) {
	diskFull := syscall.ENOSPC
	if runtime.GOOS == "windows" {
		diskFull = syscall.Errno(112) // ERROR_DISK_FULL
	}
	tests := map[string]struct {
		err  error
		want bool
	}{
		"no error":       {},
		"disk is full":   {err: fmt.Errorf("open: %w", &fs.PathError{Op: "write", Path: "x", Err: diskFull}), want: true},
		"writer failed":  {err: fmt.Errorf("open: %w", errors.Join(sdkjournal.ErrWriterFailed, errors.New("memory fault"))), want: true},
		"no permission":  {err: fs.ErrPermission},
		"stream is busy": {err: ErrStreamBusy},
		"canceled":       {err: context.Canceled},
		"newer format":   {err: sdkjournal.ErrUnsupportedJournal},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, IsStorageFailure(test.err))
		})
	}
}
