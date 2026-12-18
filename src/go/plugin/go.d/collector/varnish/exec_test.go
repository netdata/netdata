// SPDX-License-Identifier: GPL-3.0-or-later

package varnish

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestDockerVarnishstat_args(t *testing.T) {
	tests := map[string]struct {
		timeout      time.Duration
		instanceName string
		want         []string
	}{
		"default instance": {
			timeout: 2 * time.Second,
			want:    []string{"-1", "-t", "1"},
		},
		"named instance": {
			timeout:      2 * time.Second,
			instanceName: "cache",
			want:         []string{"-1", "-t", "1", "-n", "cache"},
		},
		"timeout under two seconds": {
			timeout: 1500 * time.Millisecond,
			want:    []string{"-1", "-t", "0"},
		},
		"timeout under one second": {
			timeout: 500 * time.Millisecond,
			want:    []string{"-1", "-t", "0"},
		},
		"fractional timeout": {
			timeout: 5500 * time.Millisecond,
			want:    []string{"-1", "-t", "4"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			v := &dockerVarnishstat{
				timeout:      test.timeout,
				instanceName: test.instanceName,
			}

			assert.Equal(t, test.want, v.args())
		})
	}
}
