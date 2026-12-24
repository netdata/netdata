// SPDX-License-Identifier: GPL-3.0-or-later

package maxscale

type (
	maxscaleResponse struct {
		Data *struct { // nil when the server is not MaxScale
			Attributes struct {
				Uptime int64 `json:"uptime"` // seconds
			} `json:"attributes"`
		} `json:"data"`
	}

	threadsResponse struct {
		Data []thread `json:"data"`
	}
	thread struct {
		Attributes struct {
			Stats threadStats `json:"stats"`
		} `json:"attributes"`
	}
	threadStats struct {
		State              string `json:"state"`    // empty before MaxScale 23.02
		Sessions           *int64 `json:"sessions"` // nil before MaxScale 22.08
		Zombies            *int64 `json:"zombies"`  // nil before MaxScale 22.08
		Reads              int64  `json:"reads"`
		Writes             int64  `json:"writes"`
		Accepts            int64  `json:"accepts"`
		Errors             int64  `json:"errors"`
		Hangups            int64  `json:"hangups"`
		CurrentDescriptors int64  `json:"current_descriptors"`
		QCCache            struct {
			Hits      int64 `json:"hits"`
			Misses    int64 `json:"misses"`
			Inserts   int64 `json:"inserts"`
			Evictions int64 `json:"evictions"`
		} `json:"query_classifier_cache"`
	}

	serversResponse struct {
		Data []server `json:"data"`
	}
	server struct {
		Name       string `json:"id"`
		Attributes struct {
			State      string `json:"state"` // a list, such as "Slave, Running"
			Parameters struct {
				// MaxScale connects either to an address and port, or to a Unix socket. The others are null.
				Address string `json:"address"`
				Port    int    `json:"port"`
				Socket  string `json:"socket"`
			} `json:"parameters"`
			Statistics struct {
				Connections int64 `json:"connections"`
			} `json:"statistics"`
		} `json:"attributes"`
	}
)
