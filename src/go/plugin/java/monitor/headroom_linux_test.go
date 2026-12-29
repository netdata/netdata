// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
)

func TestHasHeadroom(t *testing.T) {
	const (
		enough = "MemFree: 1 kB\nMemAvailable: 98304 kB\n"
		nested = "0::/slice/app\n"
	)
	tests := map[string]struct {
		meminfo string
		cgroup  string
		limits  map[string]string
		want    bool
	}{
		"no limits": {
			meminfo: enough,
			cgroup:  nested,
			limits:  map[string]string{"slice/app/memory.max": "max\n", "slice/memory.max": "max\n"},
			want:    true,
		},
		"root cgroup": {
			meminfo: enough,
			cgroup:  "0::/\n",
			want:    true,
		},
		"enough below the parent limit": {
			meminfo: enough,
			cgroup:  nested,
			limits: map[string]string{
				"slice/app/memory.max": "max\n",
				"slice/memory.max":     "100663297\n",
				"slice/memory.current": "1\n",
			},
			want: true,
		},
		"too little below the parent limit": {
			meminfo: enough,
			cgroup:  nested,
			limits: map[string]string{
				"slice/app/memory.max": "max\n",
				"slice/memory.max":     "100663297\n",
				"slice/memory.current": "2\n",
			},
		},
		"enough below the limit where the kernel slows down": {
			meminfo: enough,
			cgroup:  nested,
			limits: map[string]string{
				"slice/app/memory.max": "max\n",
				"slice/memory.max":     "max\n",
				"slice/memory.high":    "100663297\n",
				"slice/memory.current": "1\n",
			},
			want: true,
		},
		"too little below the limit where the kernel slows down": {
			meminfo: enough,
			cgroup:  nested,
			limits: map[string]string{
				"slice/app/memory.max": "max\n",
				"slice/memory.max":     "1000663297\n",
				"slice/memory.high":    "100663297\n",
				"slice/memory.current": "2\n",
			},
		},
		"unreadable limit where the kernel slows down": {
			meminfo: enough,
			cgroup:  nested,
			limits: map[string]string{
				"slice/app/memory.max":  "max\n",
				"slice/app/memory.high": "high\n",
				"slice/memory.max":      "max\n",
			},
		},
		"enough below the root of a namespace": {
			meminfo: enough,
			cgroup:  "0::/app\n",
			limits: map[string]string{
				"app/memory.max": "max\n",
				"memory.max":     "100663297\n",
				"memory.current": "1\n",
			},
			want: true,
		},
		"too little below the root of a namespace": {
			meminfo: enough,
			cgroup:  "0::/app\n",
			limits: map[string]string{
				"app/memory.max": "max\n",
				"memory.max":     "100663297\n",
				"memory.current": "2\n",
			},
		},
		"unknown parent limit": {
			meminfo: enough,
			cgroup:  nested,
			limits:  map[string]string{"slice/app/memory.max": "max\n"},
		},
		"too little host memory": {
			meminfo: "MemAvailable: 98303 kB\n",
			cgroup:  "0::/\n",
		},
		"unknown host memory": {
			meminfo: "MemFree: 98304 kB\n",
			cgroup:  "0::/\n",
		},
		"cgroup v1": {
			meminfo: enough,
			cgroup:  "1:memory:/\n0::/\n",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			r, cgroups := fakeproc.New(t), t.TempDir()
			r.Write("meminfo", test.meminfo)
			r.WriteOf(fakeproc.PID, "cgroup", test.cgroup)
			for path := range test.limits {
				// The kernel gives every group both limits.
				dir := filepath.Join(cgroups, filepath.Dir(path))
				require.NoError(t, os.MkdirAll(dir, 0700))
				if test.limits[filepath.Dir(path)+"/memory.high"] == "" {
					require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.high"), []byte("max\n"), 0600))
				}
			}
			for path, value := range test.limits {
				path = filepath.Join(cgroups, path)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
				require.NoError(t, os.WriteFile(path, []byte(value), 0600))
			}
			require.Equal(t, test.want, hasHeadroom(r.Dir, cgroups, fakeproc.PID))
		})
	}
}
