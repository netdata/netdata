// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"iter"
	"maps"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// Store the fields that survive a read in which some payloads are damaged. The journal index and entry are intact.
func TestStream_RequiredEvidence(t *testing.T) {
	at := time.Now().Truncate(time.Second)
	marker := map[string]string{
		fieldTime:            strconv.FormatInt(at.UnixMicro(), 10),
		FieldEvent:           EventSample,
		FieldSource:          SourceReport,
		FieldSampleID:        "r1",
		FieldServerTime:      at.UTC().Format(timeLayout),
		FieldInterval:        "10000",
		FieldSessions:        "0",
		FieldHeads:           "0",
		FieldStoredSessions:  "0",
		FieldBlockedSessions: "0",
	}
	session := map[string]string{
		fieldTime:            marker[fieldTime],
		FieldEvent:           EventSession,
		FieldSource:          SourceReport,
		FieldSampleID:        marker[FieldSampleID],
		FieldSession:         "51",
		FieldHead:            string(HeadSession),
		FieldBlockedSessions: "1",
		FieldLongestWait:     "0",
	}
	brokenDisplay := maps.Clone(session)
	unnamed := maps.Clone(session)
	unnamed[FieldHead] = string(HeadTransaction)
	unnamed[FieldGroupBlockedSessions] = "2"
	brokenDisplay[FieldCPUTime] = "damaged unused payload"
	gap := map[string]string{
		fieldTime:       marker[fieldTime],
		FieldEvent:      EventGap,
		FieldGapFrom:    at.Add(-time.Hour).UTC().Format(timeLayout),
		FieldGapTo:      at.UTC().Format(timeLayout),
		FieldGapResult:  GapComplete,
		FieldGapSamples: "0",
	}
	openGap := maps.Clone(gap)
	openGap[FieldGapResult] = GapOpen
	openGap[FieldGapServerFrom] = gap[FieldGapFrom]
	openGap[FieldGapServerTo] = gap[FieldGapTo]
	delete(openGap, FieldGapSamples)
	for name, test := range map[string]struct {
		fields map[string]string
		omit   string
		scan   string
	}{
		"known zero blocked count":        {marker, "", "samples"},
		"missing blocked count":           {marker, FieldBlockedSessions, "samples"},
		"missing head count":              {marker, FieldHeads, "samples"},
		"missing timestamp":               {marker, fieldTime, "samples"},
		"missing interval":                {marker, FieldInterval, "samples"},
		"missing source":                  {marker, FieldSource, "samples"},
		"marker without session ID":       {marker, "", "reported"},
		"session without session ID":      {session, FieldSession, "reported"},
		"missing event for report replay": {session, FieldEvent, "reported"},
		"missing stored row count":        {marker, FieldStoredSessions, "reported"},
		"missing clock for replay":        {marker, FieldServerTime, "reported"},
		"malformed unused field":          {brokenDisplay, "", "heads"},
		"missing blocker count":           {session, FieldBlockedSessions, "heads"},
		"missing unnamed group total":     {unnamed, FieldGroupBlockedSessions, "heads"},
		"closed gap with zero reports":    {gap, "", "gaps"},
		"closed gap missing report count": {gap, FieldGapSamples, "gaps"},
		"open gap without report count":   {openGap, "", "gaps"},
		"open gap missing server from":    {openGap, FieldGapServerFrom, "gaps"},
		"open gap missing server to":      {openGap, FieldGapServerTo, "gaps"},
	} {
		t.Run(name, func(t *testing.T) {
			fields := maps.Clone(test.fields)
			delete(fields, test.omit)
			stream := writeTestFields(t, at, fields)
			var count int
			var err error
			switch test.scan {
			case "samples":
				count, err = scanResult(stream.Samples(t.Context(), at.Add(-time.Minute)))
			case "reported":
				count, err = scanResult(stream.Reported(t.Context(), at.Add(-time.Minute)))
			case "heads":
				count, err = scanResult(stream.Heads(t.Context(), at.Add(-time.Minute)))
			case "gaps":
				count, err = scanResult(stream.Gaps(t.Context(), at.Add(-time.Minute)))
			}
			if test.omit != "" {
				assert.ErrorContains(t, err, test.omit)
				assert.Zero(t, count)
			} else {
				require.NoError(t, err)
				assert.Equal(t, 1, count)
			}
		})
	}
}

func scanResult[T any](rows iter.Seq2[T, error]) (int, error) {
	count := 0
	for _, err := range rows {
		if err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

type testFieldsEncoder struct{ at time.Time }

func (e testFieldsEncoder) Encode(values map[string]string, fields *eventjournal.Fields) error {
	fields.SetTimestamp(e.at.UnixMicro(), 0)
	for name, value := range values {
		fields.AddString(name, value)
	}
	return nil
}

func writeTestFields(t *testing.T, at time.Time, values map[string]string) *Stream {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, eventjournal.JobStreamName("local"))
	host, err := testHost(t).Fresh()
	require.NoError(t, err)
	writer, err := eventjournal.OpenWriter(t.Context(), eventjournal.WriterConfig[map[string]string]{
		Dir:    dir,
		Source: journalName,
		Policy: eventjournal.Policy{
			MaxSize: DefaultMaxSize,
		},
		Host:                host,
		UniqueOwnerRealtime: true,
		Encoder: testFieldsEncoder{
			at: at,
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, writer.Close()) })
	require.NoError(t, writer.Start())
	require.NoError(t, writer.Write(values))
	require.NoError(t, writer.Flush())
	streams, err := NewStore(root, eventjournal.NewHostIdentity(eventjournal.DefaultHostConfig)).Streams()
	require.NoError(t, err)
	require.Len(t, streams, 1)
	return streams[0]
}
