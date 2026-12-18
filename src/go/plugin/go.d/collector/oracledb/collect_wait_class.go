// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"context"
	"fmt"
)

// queryWaitClass reads the cumulative time waited per wait class, in centiseconds. It covers the job's container: the
// whole instance in the CDB root or a non-CDB database, the PDB itself in a PDB. charts.yaml turns it into the average
// number of sessions waiting.
const queryWaitClass = `
SELECT
    wait_class,
    time_waited
FROM
    v$system_wait_class
WHERE
    wait_class != 'Idle'
`

func (c *Collector) collectWaitClass(ctx context.Context, s *snapshot) error {
	return c.forEachRow(ctx, queryWaitClass, func(r row) error {
		class := r["WAIT_CLASS"]
		value, err := r.number("TIME_WAITED")
		if err != nil {
			return fmt.Errorf("wait class %q: %w", class, err)
		}
		s.waitClasses[class] = value
		return nil
	})
}
