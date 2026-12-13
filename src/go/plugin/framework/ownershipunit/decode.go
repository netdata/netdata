// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"errors"

	"gopkg.in/yaml.v2"
)

// ErrConfigDecode is returned by a ConfigDecoder when the configuration does
// not decode into the value a collector passes. It quotes no configured value.
var ErrConfigDecode = errors.New("the configuration does not decode into the collector's target fields")

// ConfigDecoder returns the decoder a collector's target identity declaration
// receives. It decodes the job's configuration as written, with secret
// references unresolved, into the value the collector passes: a struct that
// names only the fields identifying the target, pre-filled with the
// collector's defaults. Keys the struct does not name are ignored, so no other
// field can make it fail, and omitted keys keep their pre-filled values.
//
// The configuration goes through YAML text once, as a job file does, so a
// job read from a file and the same job submitted through DynCfg as JSON
// decode alike, whatever map and number types their parsing produced.
func ConfigDecoder(config map[string]any) func(into any) error {
	var (
		payload []byte
		err     error
		encoded bool
	)
	return func(into any) error {
		if !encoded {
			payload, err = yaml.Marshal(config)
			encoded = true
		}
		if err != nil || yaml.Unmarshal(payload, into) != nil {
			return ErrConfigDecode
		}
		return nil
	}
}
