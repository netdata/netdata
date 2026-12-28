// SPDX-License-Identifier: GPL-3.0-or-later

package icecast

import "encoding/json"

type (
	// statusResponse is the part of the Icecast status page that the collector reads.
	statusResponse struct {
		IceStats *struct { // nil when the server is not Icecast
			Sources sourceList `json:"source"` // missing while no source is connected
		} `json:"icestats"`
	}
	sourceList  []sourceStats
	sourceStats struct {
		// Several sources can have the same name. A mount point that only passes its listeners to a fallback has none.
		Name      sourceName `json:"server_name"`
		Listeners int64      `json:"listeners"`
	}
	sourceName string
)

// UnmarshalJSON decodes an object as well as an array: Icecast sends no array when it has only one source.
func (l *sourceList) UnmarshalJSON(data []byte) error {
	if data[0] == '{' {
		*l = make(sourceList, 1)
		return json.Unmarshal(data, &(*l)[0])
	}
	return json.Unmarshal(data, (*[]sourceStats)(l))
}

// UnmarshalJSON also decodes a name without quotes: Icecast sends a name that looks like a number or a boolean, such as
// 538 or true, as one. An empty name is null.
func (n *sourceName) UnmarshalJSON(data []byte) error {
	if data[0] == '"' {
		return json.Unmarshal(data, (*string)(n))
	}
	if string(data) != "null" {
		*n = sourceName(data)
	}
	return nil
}
