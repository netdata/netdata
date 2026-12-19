// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dmcache

import (
	"bufio"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCacheStatus(t *testing.T) {
	// Output of a 6.12 kernel: a writethrough and a writeback device with the smq policy.
	smq, err := os.ReadFile("testdata/dmsetup-status-cache-smq.txt")
	require.NoError(t, err)

	tests := map[string]struct {
		output  string
		want    map[string]*cacheDevice
		wantErr string
	}{
		"devices": {
			output: string(smq),
			want: map[string]*cacheDevice{
				"lab.cache": {
					name:                 "lab.cache",
					metadataBlockSectors: 8,
					metadataUsedBlocks:   9,
					metadataTotalBlocks:  1024,
					cacheBlockSectors:    256,
					cacheUsedBlocks:      85,
					cacheTotalBlocks:     128,
					readHits:             1305,
					readMisses:           635,
					writeHits:            468,
					writeMisses:          282,
					demotions:            0,
					promotions:           85,
					dirtyBlocks:          0,
				},
				"vg_lab-cached": {
					name:                 "vg_lab-cached",
					metadataBlockSectors: 8,
					metadataUsedBlocks:   11,
					metadataTotalBlocks:  2048,
					cacheBlockSectors:    128,
					cacheUsedBlocks:      510,
					cacheTotalBlocks:     1024,
					readHits:             1930,
					readMisses:           30,
					writeHits:            550,
					writeMisses:          0,
					demotions:            0,
					promotions:           510,
					dirtyBlocks:          300,
				},
			},
		},
		"no cache devices": {
			output: "",
			want:   map[string]*cacheDevice{},
		},
		"no device-mapper devices": {
			output: "No devices found\n",
			want:   map[string]*cacheDevice{},
		},
		"blank lines": {
			output: "\n  \n",
			want:   map[string]*cacheDevice{},
		},
		"cache in fail mode": {
			output:  string(smq) + "vg-failed: 0 131072 cache Fail\n",
			wantErr: `device "vg-failed": the kernel reports the cache status as "Fail"`,
		},
		"unreadable cache metadata": {
			output:  "vg-failed: 0 131072 cache Error\n",
			wantErr: `device "vg-failed": the kernel reports the cache status as "Error"`,
		},
		"truncated line": {
			output:  "vg-cache: 0 42 cache\n",
			wantErr: `device "vg-cache": want at least 15 fields, got 4`,
		},
		"not a status line": {
			output:  "unexpected output\n",
			wantErr: "unexpected line",
		},
		"bad number": {
			output:  "vg-cache: 0 42 cache 8 1/5 64 6/9 7 x 9 10 2 3 4\n",
			wantErr: `device "vg-cache": read misses`,
		},
		"bad block count": {
			output:  "vg-cache: 0 42 cache 8 1/5 64 6/x 7 8 9 10 2 3 4\n",
			wantErr: `device "vg-cache": cache blocks`,
		},
		"block count without total": {
			output:  "vg-cache: 0 42 cache 8 1 64 6/9 7 8 9 10 2 3 4\n",
			wantErr: `device "vg-cache": metadata blocks: want <used>/<total>`,
		},
		"line too long": {
			output:  strings.Repeat("x", bufio.MaxScanTokenSize+1),
			wantErr: "read output",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			devices, err := parseCacheStatus([]byte(test.output))
			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, devices)
		})
	}
}
