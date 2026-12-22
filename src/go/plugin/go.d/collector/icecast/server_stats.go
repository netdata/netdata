// SPDX-License-Identifier: GPL-3.0-or-later

package icecast

import (
	"encoding/json"
	"errors"
)

type (
	serverStats struct {
		IceStats *struct {
			Source iceSource `json:"source"`
		} `json:"icestats"`
	}
	iceSource   []sourceStats
	sourceStats struct {
		ServerName  string `json:"server_name"`
		StreamStart string `json:"stream_start"`
		Listeners   int64  `json:"listeners"`
	}
)

func (i *iceSource) UnmarshalJSON(data []byte) error {
	// Icecast sends an object for one source and an array for several.
	// encoding/json passes a complete JSON value without leading whitespace.
	switch data[0] {
	case '[':
		return json.Unmarshal(data, (*[]sourceStats)(i))
	case '{':
		var src sourceStats
		if err := json.Unmarshal(data, &src); err != nil {
			return err
		}
		*i = iceSource{src}
		return nil
	default:
		return errors.New("invalid source data type: expected array or object")
	}
}
