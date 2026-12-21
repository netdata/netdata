// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package intelgpu

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// gpuSample holds the charted values of one intel_gpu_top sample: averages since the previous sample.
type gpuSample struct {
	Frequency struct {
		Actual float64 `json:"actual"`
	} `json:"frequency"`
	// Power is zero when intel_gpu_top reports none: for a discrete GPU, or without the power counters of the processor.
	Power struct {
		GPU     float64 `json:"GPU"`
		Package float64 `json:"Package"`
	} `json:"power"`
	Engines map[string]engineSample `json:"engines"`
}

type engineSample struct {
	Busy float64 `json:"busy"`
}

func parseSample(data []byte) (*gpuSample, error) {
	var sample gpuSample
	if err := json.Unmarshal(data, &sample); err != nil {
		return nil, fmt.Errorf("decode intel_gpu_top sample: %w", err)
	}
	if len(sample.Engines) == 0 {
		return nil, errors.New("intel_gpu_top reported no engines")
	}
	return &sample, nil
}

// sampleDecoder assembles each top-level JSON object of the intel_gpu_top output into one sample, from a "{" line to
// a line starting with "}"; lines outside an object are skipped. intel_gpu_top ends a sample's closing line with ","
// when it starts the next one; the comma is dropped.
//
// The first sample is skipped: intel_gpu_top measures it while it starts, over almost no time.
type sampleDecoder struct {
	buf          bytes.Buffer
	firstSkipped bool
}

func (d *sampleDecoder) Decode(line []byte) ([]byte, bool) {
	if len(line) == 0 || d.buf.Len() == 0 && string(line) != "{" {
		return nil, false
	}
	if string(line) == "}," {
		line = line[:1]
	}
	d.buf.Write(line)
	d.buf.WriteByte('\n')
	if line[0] != '}' {
		return nil, false
	}
	sample := bytes.Clone(d.buf.Bytes())
	d.buf.Reset()
	if !d.firstSkipped {
		d.firstSkipped = true
		return nil, false
	}
	return sample, true
}
