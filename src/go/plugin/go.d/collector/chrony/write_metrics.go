// SPDX-License-Identifier: GPL-3.0-or-later

package chrony

import (
	"math"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"

	"github.com/facebook/time/ntp/chrony"
)

func (m *metrics) writeTracking(r *chrony.ReplyTracking, collectedAt time.Time) {
	age := math.NaN()
	if r.RefTime.Year() != 1970 { // chronyd has no reference measurement just after a restart
		age = float64(collectedAt.Unix() - r.RefTime.Unix())
	}

	// The Agent receives integers; the charts divide by the same scale. The correction and the frequency are
	// magnitudes, as chronyc prints them: the sign, which tells whether the clock is fast or slow, is dropped.
	const scale = 1e9
	m.tracking.ObserveFields(map[string]metrix.SampleValue{
		"stratum":              float64(r.Stratum),
		"current_correction":   math.Abs(r.CurrentCorrection) * scale,
		"root_delay":           r.RootDelay * scale,
		"root_dispersion":      r.RootDispersion * scale,
		"last_offset":          r.LastOffset * scale,
		"rms_offset":           r.RMSOffset * scale,
		"frequency":            math.Abs(r.FreqPPM) * scale,
		"residual_frequency":   r.ResidFreqPPM * scale,
		"skew":                 r.SkewPPM * scale,
		"update_interval":      r.LastUpdateInterval * scale,
		"ref_measurement_time": age,
	})

	if int(r.LeapStatus) < len(leapStates) {
		m.leapStatus.Enable(leapStates[r.LeapStatus])
	} else {
		m.leapStatus.Enable() // Unknown codes leave all four states inactive.
	}
}

// writeActivity writes gaps for a nil reply: the activity request failed.
func (m *metrics) writeActivity(r *chrony.ReplyActivity) {
	online, offline := math.NaN(), math.NaN()
	burstOnline, burstOffline, unresolved := math.NaN(), math.NaN(), math.NaN()
	if r != nil {
		online, offline = float64(r.Online), float64(r.Offline)
		burstOnline, burstOffline = float64(r.BurstOnline), float64(r.BurstOffline)
		unresolved = float64(r.Unresolved)
	}
	m.activity.ObserveFields(map[string]metrix.SampleValue{
		"online":        online,
		"offline":       offline,
		"burst_online":  burstOnline,
		"burst_offline": burstOffline,
		"unresolved":    unresolved,
	})
}

func (m *metrics) writePackets(totals packetTotals) {
	m.packets.ObserveFields(map[string]metrix.SampleValue{
		"ntp_received":     totals.ntpReceived,
		"ntp_dropped":      totals.ntpDropped,
		"command_received": totals.commandReceived,
		"command_dropped":  totals.commandDropped,
	})
}
