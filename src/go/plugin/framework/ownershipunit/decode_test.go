// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

type decodeTarget struct {
	Address string `yaml:"address"`
	Options struct {
		Port string `yaml:"port"`
	} `yaml:"options"`
}

func decodeFromYAML(t *testing.T, config string) (decodeTarget, error) {
	t.Helper()
	var m map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(config), &m))
	return decodeInto(m)
}

func decodeFromJSON(t *testing.T, config string) (decodeTarget, error) {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(config), &m))
	return decodeInto(m)
}

func decodeInto(config map[string]any) (decodeTarget, error) {
	target := decodeTarget{}
	target.Options.Port = "161"
	err := ConfigDecoder(config)(&target)
	return target, err
}

func TestConfigDecoder(t *testing.T) {
	want := func(address, port string) decodeTarget {
		var target decodeTarget
		target.Address, target.Options.Port = address, port
		return target
	}
	tests := map[string]struct {
		yaml string
		json string
		want decodeTarget
	}{
		"omitted key keeps the default": {
			yaml: "address: 192.0.2.10\n",
			json: `{"address": "192.0.2.10"}`,
			want: want("192.0.2.10", "161"),
		},
		"number, quoted number and JSON number are equal": {
			yaml: "address: 192.0.2.10\noptions: {port: 1161}\n",
			json: `{"address": "192.0.2.10", "options": {"port": 1161}}`,
			want: want("192.0.2.10", "1161"),
		},
		"other YAML spellings of the number": {
			yaml: "address: 192.0.2.10\noptions: {port: 0x489}\n",
			json: `{"address": "192.0.2.10", "options": {"port": 1161.0}}`,
			want: want("192.0.2.10", "1161"),
		},
		"YAML float spelling": {
			yaml: "address: 192.0.2.10\noptions: {port: 1161.0}\n",
			json: `{"address": "192.0.2.10", "options": {"port": 1161}}`,
			want: want("192.0.2.10", "1161"),
		},
		"quoted number": {
			yaml: "address: 192.0.2.10\noptions: {port: '1161'}\n",
			json: `{"address": "192.0.2.10", "options": {"port": "1161"}}`,
			want: want("192.0.2.10", "1161"),
		},
		"references in identifying fields stay as written": {
			yaml: "address: ${env:HOST}\noptions: {port: '${env:PORT}'}\n",
			json: `{"address": "${env:HOST}", "options": {"port": "${env:PORT}"}}`,
			want: want("${env:HOST}", "${env:PORT}"),
		},
		"other fields are never decoded": {
			yaml: "address: 192.0.2.10\ntimeout: ${env:TIMEOUT}\nretries: [1, 2]\noptions: {version: x, port: 1161}\n",
			json: `{"address": "192.0.2.10", "timeout": "${env:TIMEOUT}", "retries": [1, 2], "options": {"version": "x", "port": 1161}}`,
			want: want("192.0.2.10", "1161"),
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			fromYAML, err := decodeFromYAML(t, test.yaml)
			require.NoError(t, err)
			fromJSON, err := decodeFromJSON(t, test.json)
			require.NoError(t, err)

			assert.Equal(t, test.want, fromYAML)
			assert.Equal(t, test.want, fromJSON)
		})
	}
}

// A structural mismatch in an identifying field fails with an error that
// quotes no configured value.
func TestConfigDecoderMismatch(t *testing.T) {
	_, err := decodeFromYAML(t, "address: [sentinel-value]\n")

	require.ErrorIs(t, err, ErrConfigDecode)
	assert.NotContains(t, err.Error(), "sentinel")
}
