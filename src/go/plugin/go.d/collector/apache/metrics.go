// SPDX-License-Identifier: GPL-3.0-or-later

package apache

// A nil field distinguishes a missing or malformed reading from a measured zero.
type serverStatus struct {
	BusyWorkers *int64
	IdleWorkers *int64
	Scoreboard  *scoreboard

	ConnsTotal          *int64
	ConnsAsyncWriting   *int64
	ConnsAsyncKeepAlive *int64
	ConnsAsyncClosing   *int64

	TotalAccesses *int64
	TotalKBytes   *int64
	Uptime        *int64
	ReqPerSec     *int64
	BytesPerSec   *int64
	BytesPerReq   *int64
}

// Field order is shared by the parser and the scoreboard instrument.
var scoreboardStates = [...]struct {
	symbol byte
	name   string
}{
	{'_', "waiting"},
	{'S', "starting"},
	{'R', "reading"},
	{'W', "sending"},
	{'K', "keepalive"},
	{'D', "dns_lookup"},
	{'C', "closing"},
	{'L', "logging"},
	{'G', "finishing"},
	{'I', "idle_cleanup"},
	{'.', "open"},
}

type scoreboard [len(scoreboardStates)]float64
