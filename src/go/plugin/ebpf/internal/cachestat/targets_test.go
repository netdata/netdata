// SPDX-License-Identifier: GPL-3.0-or-later

package cachestat

import (
	"errors"
	"strings"
	"testing"
	"testing/iotest"
)

func TestResolveTargets(t *testing.T) {
	tests := map[string]struct {
		symbols string
		want    [4]probe
	}{
		"preferred symbols can occur later": {
			symbols: `0000000000000000 T add_to_page_cache_lru
0000000000000000 T mark_page_accessed
0000000000000000 t __folio_mark_dirty
0000000000000000 t __set_page_dirty
0000000000000000 T mark_buffer_dirty
0000000000000000 T filemap_add_folio
0000000000000000 T folio_mark_accessed
0000000000000000 t account_page_dirtied
`,
			want: [4]probe{
				{symbol: "filemap_add_folio", program: "netdata_add_to_page_cache_lru_kprobe"},
				{symbol: "folio_mark_accessed", program: "netdata_mark_page_accessed_kprobe"},
				{symbol: "account_page_dirtied", program: "netdata_account_page_dirtied_kprobe"},
				{symbol: "mark_buffer_dirty", program: "netdata_mark_buffer_dirty_kprobe"},
			},
		},
		"page aliases and set page dirty": {
			symbols: `0000000000000000 T add_to_page_cache_lru
0000000000000000 W mark_page_accessed
0000000000000000 t __set_page_dirty
0000000000000000 w mark_buffer_dirty
`,
			want: [4]probe{
				{symbol: "add_to_page_cache_lru", program: "netdata_add_to_page_cache_lru_kprobe"},
				{symbol: "mark_page_accessed", program: "netdata_mark_page_accessed_kprobe"},
				{symbol: "__set_page_dirty", program: "netdata_set_page_dirty_kprobe"},
				{symbol: "mark_buffer_dirty", program: "netdata_mark_buffer_dirty_kprobe"},
			},
		},
		"folio aliases ignore module and data symbols": {
			symbols: `0000000000000000 T filemap_add_folio
0000000000000000 T folio_mark_accessed
0000000000000000 T mark_buffer_dirty
0000000000000000 D account_page_dirtied
0000000000000000 t __set_page_dirty	[some_module]
0000000000000000 t __folio_mark_dirty
`,
			want: [4]probe{
				{symbol: "filemap_add_folio", program: "netdata_add_to_page_cache_lru_kprobe"},
				{symbol: "folio_mark_accessed", program: "netdata_mark_page_accessed_kprobe"},
				{symbol: "__folio_mark_dirty", program: "netdata_folio_mark_dirty_kprobe"},
				{symbol: "mark_buffer_dirty", program: "netdata_mark_buffer_dirty_kprobe"},
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			targets, err := resolveTargets(strings.NewReader(tt.symbols))
			if err != nil {
				t.Fatal(err)
			}
			if targets != tt.want {
				t.Errorf("targets = %+v, want %+v", targets, tt.want)
			}
		})
	}
}

func TestSelectDirectPrograms(t *testing.T) {
	for _, dirty := range []string{"account_page_dirtied", "__set_page_dirty", "__folio_mark_dirty"} {
		t.Run(dirty, func(t *testing.T) {
			symbols := "0 T add_to_page_cache_lru\n0 T mark_page_accessed\n0 T " + dirty + "\n0 T mark_buffer_dirty\n"
			original, err := resolveTargets(strings.NewReader(symbols))
			if err != nil {
				t.Fatal(err)
			}
			for _, tt := range []struct {
				name        string
				collectPIDs bool
				programs    [4]string
			}{
				{
					name:     "host",
					programs: [4]string{"cstat_add", "cstat_access", "cstat_dirtied", "cstat_buffer"},
				},
				{
					name:        "PID",
					collectPIDs: true,
					programs:    [4]string{"cstat_map_add", "cstat_map_access", "cstat_map_dirtied", "cstat_map_buffer"},
				},
			} {
				t.Run(tt.name, func(t *testing.T) {
					targets := original
					selected := selectDirectPrograms(&targets, tt.collectPIDs)
					if dirty == "__set_page_dirty" {
						if selected || targets != original {
							t.Fatalf("filtered target must keep its released programs, got %+v", targets)
						}
						return
					}
					if !selected {
						t.Fatal("direct target must select direct programs")
					}
					for i, want := range tt.programs {
						if targets[i].symbol != original[i].symbol || targets[i].program != want {
							t.Errorf("target %d = %+v, want %s on %s", i, targets[i], want, original[i].symbol)
						}
					}
				})
			}
		})
	}
}

func TestResolveTargetsRequiresEverySymbol(t *testing.T) {
	symbols := `0000000000000000 T filemap_add_folio
0000000000000000 T folio_mark_accessed
0000000000000000 t __folio_mark_dirty
0000000000000000 T mark_buffer_dirty	[some_module]
0000000000000000 D mark_buffer_dirty
`
	targets, err := resolveTargets(strings.NewReader(symbols))
	if err == nil || !strings.Contains(err.Error(), "mark_buffer_dirty") {
		t.Fatalf("error = %v, want missing mark_buffer_dirty", err)
	}
	if targets != ([4]probe{}) {
		t.Errorf("returned partial targets %+v", targets)
	}
}

func TestResolveTargetsPropagatesReadError(t *testing.T) {
	readErr := errors.New("symbol table read failed")
	_, err := resolveTargets(iotest.ErrReader(readErr))
	if !errors.Is(err, readErr) {
		t.Errorf("error = %v, want %v", err, readErr)
	}
}
