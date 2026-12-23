// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

func TestFieldParser_Numbers(t *testing.T) {
	var p fieldParser
	var row StoredSession
	p.session(&row, FieldSession, []byte(strconv.Itoa(math.MaxInt)))
	p.session(&row, FieldTransactionID, []byte("9223372036854775807"))
	p.session(&row, FieldLogicalReads, []byte("4294967296"))
	p.session(&row, FieldWrites, []byte("4294967297"))
	p.session(&row, fieldTime, []byte("1700000000000000"))
	p.session(&row, FieldDuration, []byte("9223372036854"))
	require.NoError(t, p.err)
	assert.Equal(t, math.MaxInt, row.Session.ID)
	assert.Equal(t, int64(math.MaxInt64), row.TransactionID)
	assert.Equal(t, &Request{
		LogicalReads: 1 << 32,
		Writes:       1<<32 + 1,
	}, row.Request)
	assert.Equal(t, time.UnixMicro(1700000000000000), row.Time)
	assert.Equal(t, 9223372036854*time.Millisecond, row.Duration)

	for name, test := range map[string]struct{ field, value string }{
		"native integer overflow":    {FieldSession, strconv.FormatUint(uint64(math.MaxInt)+1, 10)},
		"positive duration overflow": {FieldInterval, "9223372036855"},
		"negative duration overflow": {FieldWaitTime, "-9223372036855"},
	} {
		t.Run(name, func(t *testing.T) {
			var p fieldParser
			p.session(&StoredSession{}, test.field, []byte(test.value))
			assert.ErrorIs(t, p.err, strconv.ErrRange)
		})
	}
}

func TestNoSampleID(t *testing.T) {
	recorder := newTestRecorder(t, newTestStore(t, t.TempDir()), "local", DefaultPolicy())
	now := time.Now().Truncate(time.Second)
	require.NoError(t, recorder.AddFailure(t.Context(), Failure{
		Time:   now.Add(-time.Minute),
		Reason: "timeout",
	}))
	require.NoError(
		t,
		recorder.AddGap(t.Context(), Gap{
			Time:   now,
			From:   now.Add(-time.Minute),
			To:     now,
			Result: GapOpen,
		}),
	)
	require.NoError(
		t,
		recorder.AddSample(
			t.Context(),
			Sample{
				ID:     "first",
				Time:   now,
				Source: SourceAgent,
			},
			[]Session{{ID: 51, Role: RoleRunning}},
		),
	)
	require.NoError(t, recorder.Flush(t.Context()))

	var events []string
	for entry, err := range eventjournal.Scan(t.Context(), eventjournal.ScanConfig{
		Dir:     recorder.Dir(),
		Matches: []eventjournal.FieldMatch{{Name: FieldSampleID, Value: NoSampleID}},
	}) {
		require.NoError(t, err)
		require.NoError(t, entry.Fields(func(name, value []byte) error {
			if string(name) == FieldEvent {
				events = append(events, string(value))
			}
			return nil
		}))
	}
	assert.Equal(t, []string{EventFailed, EventGap}, events)
}
