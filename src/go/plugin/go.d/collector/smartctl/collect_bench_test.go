// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Measure steady device polls including JSON handling, excluding external command latency.
func BenchmarkDevicePoll(b *testing.B) {
	withReading := func(data []byte, field string) []byte {
		prefix := bytes.TrimSuffix(bytes.TrimSpace(data), []byte("}"))
		return append(bytes.Clone(prefix), ","+field+"}"...)
	}
	for name, data := range map[string][]byte{
		"ATA": dataTypeSataDeviceSSDSdc,
		"ATAEndurance": withReading(dataTypeSataDeviceSSDSdc,
			`"ata_device_statistics":{"pages":[{"number":7,"table":[{"offset":8,"value":3,"flags":{"valid":true}}]}]}`),
		"SASEndurance": withReading(dataTypeScsiDeviceSda, `"scsi_percentage_used_endurance_indicator":20`),
		"NVMe":         dataTypeNvmeDeviceNvme0,
	} {
		b.Run(name, func(b *testing.B) {
			collr := New()
			collr.NoCheckPowerMode = "never"
			collr.exec = &mockSmartctlCliExec{
				scanData:       []byte(`{"devices":[{"name":"/dev/sda","type":"auto"}]}`),
				deviceDataFunc: func(_, _, _ string) ([]byte, error) { return data, nil },
			}
			require.NoError(b, collr.collect())
			require.NotEmpty(b, collr.ChartTemplateSet().Entries())
			b.ReportAllocs()
			for b.Loop() {
				collr.forceDevicePoll = true
				if err := collr.collect(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Include the V2 store commit on both the common cached path and full device polls.
func BenchmarkCollectionCycle(b *testing.B) {
	for _, mode := range []string{"cached", "poll"} {
		b.Run(mode, func(b *testing.B) {
			collr := New()
			collr.exec = prepareMockOkTypeSata()
			ctx := b.Context()
			managed, ok := metrix.AsCycleManagedStore(collr.MetricStore())
			require.True(b, ok)
			cycle := managed.CycleController()
			collect := func() {
				cycle.BeginCycle()
				if err := collr.Collect(ctx); err != nil {
					cycle.AbortCycle()
					b.Fatal(err)
				}
				if err := cycle.CommitCycleSuccess(); err != nil {
					b.Fatal(err)
				}
			}
			collect()
			require.Len(b, collr.ChartTemplateSet().Entries(), 2)
			b.ReportAllocs()
			for b.Loop() {
				collr.forceDevicePoll = mode == "poll"
				collect()
			}
		})
	}
}
