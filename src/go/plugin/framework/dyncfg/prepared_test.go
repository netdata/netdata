// SPDX-License-Identifier: GPL-3.0-or-later

package dyncfg

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNotificationValidate_StatusVocabulary(t *testing.T) {
	tests := map[string]struct {
		status  Status
		wantErr bool
		frame   string
	}{
		"accepted":     {status: StatusAccepted, frame: "CONFIG id1 status accepted\n\n"},
		"running":      {status: StatusRunning, frame: "CONFIG id1 status running\n\n"},
		"failed":       {status: StatusFailed, frame: "CONFIG id1 status failed\n\n"},
		"incomplete":   {status: StatusIncomplete, frame: "CONFIG id1 status incomplete\n\n"},
		"disabled":     {status: StatusDisabled, frame: "CONFIG id1 status disabled\n\n"},
		"standby":      {status: StatusStandby, frame: "CONFIG id1 status standby\n\n"},
		"unknown word": {status: Status("paused"), wantErr: true},
		"empty":        {status: Status(""), wantErr: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			notification := Notification{Kind: NotificationStatus, ID: "id1", Status: test.status}

			err := notification.Validate()
			if test.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)

			recorder := &writeRecorder{}
			notification.Emit(NewProtocolOutput(recorder))
			assert.Equal(t, []string{test.frame}, recorder.snapshot())
		})
	}
}
