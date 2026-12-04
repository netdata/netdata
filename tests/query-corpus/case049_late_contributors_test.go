// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"strconv"
	"testing"

	"github.com/netdata/netdata/tests/query-corpus/canon"
	"github.com/netdata/netdata/tests/query-corpus/daemon"
	"github.com/netdata/netdata/tests/query-corpus/fixture"
	"github.com/netdata/netdata/tests/query-corpus/stream"
)

func TestCase049LateContributors(t *testing.T) {
	const (
		context  = "fixture.case049"
		contract = "CASE-049/late-contributors"
		rows     = 8
	)
	cases := []string{"one-pass", "two-pass", "two-pass-raw", "cardinality-fold"}
	for _, name := range cases {
		registerContractComponent(t, contract, name)
	}

	// One late source joins an existing group and another creates a new
	// group. Both have an isolated gap after their first sample.
	sources := []struct {
		host, team          string
		id, start, gap, ram int
	}{
		{"case049-base", "a", 550, 1, 0, 2},
		{"case049-late-a", "a", 551, 4, 6, 4},
		{"case049-late-b", "b", 552, 4, 7, 8},
	}
	for _, src := range sources {
		dim := fixture.Dimension{ID: "ram"}
		for row := src.start; row <= rows; row++ {
			pt := fixture.Point{
				T: fixture.T0 + int64(row), Collected: strconv.Itoa(src.ram), Flags: stream.FlagNotAnomalous,
			}
			if row == src.gap {
				pt.Flags = stream.FlagEmpty
			}
			dim.Points = append(dim.Points, pt)
		}
		chart := fixture.Chart{
			ID: context + "_" + src.host, Title: "Late contributor", Context: context,
			Units: "bytes", Family: "case049", UpdateEvery: 1,
			Labels: [][2]string{{"team", src.team}}, Dimensions: []fixture.Dimension{dim},
		}
		pushLiveBurst(t, src.host, guid(src.id), chart)
		waitChartsRetention(t, src.host, chart)
	}

	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			trackContractComponent(t, contract, name)
			params := daemon.DataParams(context, fixture.T0, fixture.T0+rows, rows)
			params.Set("aggregation", "sum")
			switch name {
			case "one-pass":
				params.Set("group_by", "selected")
			case "two-pass", "two-pass-raw":
				params.Del("group_by")
				params.Del("aggregation")
				params.Set("group_by[0]", "label")
				params.Set("group_by_label[0]", "team")
				params.Set("aggregation[0]", "sum")
				params.Set("group_by[1]", "selected")
				params.Set("aggregation[1]", "sum")
				if name == "two-pass-raw" {
					params.Set("options", "jsonwrap|raw")
				}
			case "cardinality-fold":
				params.Set("group_by", "instance")
				params.Set("cardinality_limit", "1")
			}
			doc, err := td.DataV3All(params)
			if err != nil {
				t.Fatal(err)
			}
			cols, err := canon.Columns(doc)
			if err != nil {
				t.Fatal(err)
			}
			if len(cols) != 1 {
				t.Fatalf("got %d aggregate columns, want 1", len(cols))
			}
			for _, col := range cols {
				if len(col) != rows {
					t.Fatalf("got %d rows, want %d", len(col), rows)
				}
				for i, pt := range col {
					row := i + 1
					var wantPA int64
					wantValue := 0
					for _, src := range sources {
						if row < src.start {
							continue
						}
						if row == src.gap {
							wantPA = canon.AnnotationPartial
						} else {
							wantValue += src.ram
						}
					}
					if pt.T != fixture.T0+int64(row) || pt.Value == nil || *pt.Value != float64(wantValue) {
						t.Fatalf("row %d: timestamp or value differs from the fixture: %+v, want value %d", row, pt, wantValue)
					}
					if pt.PA != wantPA {
						t.Errorf("row %d: annotation %d, want %d", row, pt.PA, wantPA)
					}
				}
			}
		})
	}
}
