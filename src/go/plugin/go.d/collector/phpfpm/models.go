// SPDX-License-Identifier: GPL-3.0-or-later

package phpfpm

// poolStatus is the part of the PHP-FPM status page that the collector uses.
type poolStatus struct {
	ActiveProcesses    int64           `json:"active processes"`
	MaxActiveProcesses int64           `json:"max active processes"`
	IdleProcesses      int64           `json:"idle processes"`
	AcceptedConns      int64           `json:"accepted conn"`
	MaxChildrenReached int64           `json:"max children reached"`
	SlowRequests       int64           `json:"slow requests"`
	Processes          []processStatus `json:"processes"` // only on the full status page
}

type processStatus struct {
	State             string          `json:"state"`
	RequestDuration   requestDuration `json:"request duration"`
	LastRequestCPU    float64         `json:"last request cpu"`
	LastRequestMemory int64           `json:"last request memory"`
}

// requestDuration is in microseconds. PHP-FPM can report a negative duration as an unsigned number that does not fit
// in 64 signed bits, such as 18446744073709551227. It is read as zero.
type requestDuration int64

func (d *requestDuration) UnmarshalJSON(b []byte) error {
	*d = requestDuration(parseInt(string(b)))
	return nil
}
