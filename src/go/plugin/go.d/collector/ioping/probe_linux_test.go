// SPDX-License-Identifier: GPL-3.0-or-later

package ioping

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestProbe_CacheEvictionCoversWholePages(t *testing.T) {
	type region struct {
		offset, size int64
	}
	for name, tc := range map[string]struct {
		request  region
		pageSize int64
		want     region
	}{
		"exact complete page": {
			request:  region{4096, 4096},
			pageSize: 4096,
			want:     region{4096, 4096},
		},
		"4 KiB request within a 64 KiB page": {
			request:  region{69632, 4096},
			pageSize: 65536,
			want:     region{65536, 65536},
		},
		"request crosses a page boundary": {
			request:  region{61440, 8192},
			pageSize: 65536,
			want:     region{0, 131072},
		},
	} {
		t.Run(name, func(t *testing.T) {
			offset, size := coveringPages(tc.request.offset, tc.request.size, tc.pageSize)
			assert.Equal(t, tc.want, region{offset, size})
		})
	}
}
