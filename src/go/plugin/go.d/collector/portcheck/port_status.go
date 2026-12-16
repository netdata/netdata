// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import "time"

// portStatus is the last known status of a port and when the port got it.
type portStatus struct {
	name  string
	since time.Time
}

func (s *portStatus) set(name string) {
	if s.name != name {
		s.name = name
		s.since = time.Now()
	}
}

// wholeSeconds returns how long the port has had the status.
func (s *portStatus) wholeSeconds(now time.Time) float64 {
	return float64(now.Sub(s.since) / time.Second)
}
