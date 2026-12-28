// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// poolStatus is what zpool reports about one pool. A reading is NaN when zpool has no value for it: it prints a dash,
// as for every reading of a pool it cannot open.
type poolStatus struct {
	health        string
	usedBytes     float64
	freeBytes     float64
	utilization   float64
	fragmentation float64

	vdevs map[string]string // health by vdev path; empty for a vdev that this poll could not read
}

// parsePools returns the pools that `zpool list -p` lists, by name. Without imported pools the command prints a
// message instead of a table and succeeds.
func parsePools(output []byte) (map[string]*poolStatus, error) {
	pools := make(map[string]*poolStatus)
	if strings.TrimSpace(string(output)) == "no pools available" {
		return pools, nil
	}

	table, err := parseTable(output)
	if err != nil {
		return nil, err
	}
	for _, row := range table.rows {
		if len(row.cells) != len(table.columns) {
			return nil, fmt.Errorf(
				"row %q has %d columns, the header has %d",
				row.cells,
				len(row.cells),
				len(table.columns),
			)
		}
		pools[row.cells[0]] = &poolStatus{
			health:        strings.ToLower(table.cell(row, "HEALTH")),
			usedBytes:     parseReading(table.cell(row, "ALLOC")),
			freeBytes:     parseReading(table.cell(row, "FREE")),
			utilization:   parseReading(table.cell(row, "CAP")),
			fragmentation: parseReading(table.cell(row, "FRAG")),
		}
	}
	return pools, nil
}

// parseVdevs returns the health of every vdev that `zpool list -p -v -L <pool>` lists, by path. A path joins the names
// from the pool down to the vdev with slashes, such as tank/mirror-0/sda. Rows that only group vdevs, such as logs,
// have no health and only add to the paths below them.
func parseVdevs(output []byte) (map[string]string, error) {
	table, err := parseTable(output)
	if err != nil {
		return nil, err
	}
	if len(table.rows) < 2 {
		return nil, errors.New("no vdevs found")
	}

	type ancestor struct {
		indent int
		path   string
	}
	// The first row is the pool. It contains all other rows, also the class rows that have no indentation either.
	ancestors := []ancestor{{indent: -1, path: table.rows[0].cells[0]}}
	vdevs := make(map[string]string)

	for _, row := range table.rows[1:] {
		for ancestors[len(ancestors)-1].indent >= row.indent {
			ancestors = ancestors[:len(ancestors)-1]
		}
		path := ancestors[len(ancestors)-1].path + "/" + row.cells[0]
		ancestors = append(ancestors, ancestor{
			indent: row.indent,
			path:   path,
		})

		health := strings.ToLower(table.cell(row, "HEALTH"))
		if health == "" || health == "-" {
			continue
		}
		// OpenZFS before 2.1.3 does not number groups, so every mirror of a pool is tank/mirror. They share the path,
		// and a state other than online wins: a healthy mirror must not hide a degraded one.
		if other, ok := vdevs[path]; !ok || other == "online" {
			vdevs[path] = health
		}
	}
	return vdevs, nil
}

// zpoolTable is the table that `zpool list` prints: a header, then a row for each pool or vdev.
type zpoolTable struct {
	columns []string
	rows    []zpoolRow
}

// zpoolRow is one row. A vdev row can have fewer cells than the table has columns.
type zpoolRow struct {
	indent int
	cells  []string
}

// columnSeparator matches the space between two columns: at least two spaces, because a pool name may contain one.
var columnSeparator = regexp.MustCompile(` {2,}`)

func parseTable(output []byte) (*zpoolTable, error) {
	var table zpoolTable
	for line := range strings.Lines(string(output)) {
		text := strings.TrimSpace(line)
		if text == "" {
			continue
		}
		cells := columnSeparator.Split(text, -1)
		if table.columns == nil {
			if cells[0] != "NAME" {
				return nil, fmt.Errorf("unexpected output %q", text)
			}
			table.columns = cells
			continue
		}
		if len(cells) > len(table.columns) {
			return nil, fmt.Errorf("row %q has %d columns, the header has %d", text, len(cells), len(table.columns))
		}
		table.rows = append(table.rows, zpoolRow{
			indent: len(line) - len(strings.TrimLeft(line, " ")),
			cells:  cells,
		})
	}
	if table.columns == nil {
		return nil, errors.New("empty output")
	}
	return &table, nil
}

// cell returns the value of a row in the named column, or an empty string when the row does not have it.
func (t *zpoolTable) cell(row zpoolRow, column string) string {
	i := slices.Index(t.columns, column)
	if i < 0 || i >= len(row.cells) {
		return ""
	}
	return row.cells[i]
}

// parseReading parses a byte count or a percentage: with -p, zpool prints both as whole numbers without a unit.
func parseReading(s string) float64 {
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return math.NaN()
	}
	return float64(v)
}
