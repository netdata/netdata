// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ethtool

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseModuleEEPROM(t *testing.T) {
	tests := map[string]struct {
		output  []byte
		want    moduleDDM
		wantErr string
	}{
		"SFP module with DDM": {
			output: fixture(t, "ddm.txt"),
			want: moduleDDM{
				rxPowerDBM:   new(-23.57),
				txPowerDBM:   new(5.58),
				laserBiasMA:  new(13.088),
				temperatureC: new(38.0),
				voltageV:     new(3.4844),
			},
		},
		// ethtool prints zero power as -inf dBm.
		"zero readings": {
			output: []byte("Laser output power : 0.0000 mW / -inf dBm\nModule voltage : 0.0000 V"),
			want: moduleDDM{
				txPowerDBM: new(math.Inf(-1)),
				voltageV:   new(0.0),
			},
		},
		// ethtool names the receive power of these modules "Receiver signal OMA".
		"receive power as OMA": {
			output: []byte("Receiver signal OMA : 0.5000 mW / -3.01 dBm\nModule voltage : 3.3000 V"),
			want: moduleDDM{
				voltageV: new(3.3),
			},
		},
		// QSFP and CMIS modules report laser readings per lane.
		"QSFP module": {
			output: []byte("Module temperature : 33.21 degrees C / 91.78 degrees F\n" +
				"Module voltage : 3.2862 V\n" +
				"Laser tx bias current (Channel 1) : 6.750 mA\n" +
				"Transmit avg optical power (Channel 1) : 0.6290 mW / -2.01 dBm\n" +
				"Rcvr signal avg optical power (Channel 1) : 0.5633 mW / -2.49 dBm\n"),
			want: moduleDDM{
				temperatureC: new(33.21),
				voltageV:     new(3.2862),
			},
		},
		"module without DDM": {
			output:  fixture(t, "no-ddm.txt"),
			wantErr: "module has no DDM readings",
		},
		"unexpected output": {
			output:  []byte("unexpected output"),
			wantErr: "module has no DDM readings",
		},
		"value without unit": {
			output:  []byte("Laser bias current : incomplete"),
			wantErr: "parse Laser bias current: missing value",
		},
		"invalid number": {
			output:  []byte("Module voltage : 3,3 V"),
			wantErr: "parse Module voltage: invalid number",
		},
		"one unit of a pair": {
			output:  []byte("Laser output power : 1.0 mW"),
			wantErr: "parse Laser output power: missing compound values",
		},
		"invalid first value of a pair": {
			output:  []byte("Laser output power : bad mW / 5.58 dBm"),
			wantErr: "parse Laser output power: invalid number",
		},
		"invalid second value of a pair": {
			output:  []byte("Module temperature : 20 degrees C / bad degrees F"),
			wantErr: "parse Module temperature: invalid number",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ddm, err := parseModuleEEPROM(test.output)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, ddm)
		})
	}
}
