// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package intelgpu

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSampleDecoder(t *testing.T) {
	dec := &sampleDecoder{}
	var samples [][]byte
	for _, line := range []string{
		"[",
		"",
		"{", // the first sample is skipped
		"\t\"engines\": {",
		"\t}",
		"},",
		"{",
		"\t\"period\": {",
		"\t\t\"duration\": 900.1,",
		"\t\t\"unit\": \"ms\"",
		"\t},",
		"\t\"engines\": {",
		"\t}",
		"},",
		"{",
		"\t\"period\": {",
		"\t}",
		"},", // the line of a sample's closing brace ends when the next sample starts
	} {
		if sample, ok := dec.Decode([]byte(line)); ok {
			samples = append(samples, sample)
		}
	}
	// Samples are compared after decoding ends: a sample must not change when the decoder reuses its buffer.
	var got []string
	for _, sample := range samples {
		got = append(got, string(sample))
	}
	assert.Equal(t, []string{
		"{\n\t\"period\": {\n\t\t\"duration\": 900.1,\n\t\t\"unit\": \"ms\"\n\t},\n\t\"engines\": {\n\t}\n}\n",
		"{\n\t\"period\": {\n\t}\n}\n",
	}, got)
}
