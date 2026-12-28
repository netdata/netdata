// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"testing"
	"time"
)

// Capture holds its packet lock for each admission. Exercise both outcomes
// without timing the recorder, scheduler or disk. Time is a local trend only.
func BenchmarkHistoryAdmission(b *testing.B) {
	for _, full := range []bool{false, true} {
		name := "accepted"
		if full {
			name = "full"
		}
		b.Run(name, func(b *testing.B) {
			s := newStore("", time.Now, queueCapacity)
			r := s.Begin(defaultPolicy())
			e := transaction(time.Now().UnixMicro(), "dns.example")
			if full {
				for range cap(s.queue) {
					r.Record(e)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				r.Record(e)
				if !full {
					<-s.queue
				}
			}
		})
	}
}
