// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"context"
	"fmt"
	"math"
)

const queryWaitClass = `
SELECT
    n.wait_class AS wait_class,
    round(m.time_waited / m.intsize_csec, 3) AS wait_time
FROM
    v$waitclassmetric m,
    v$system_wait_class n
WHERE
    m.wait_class_id = n.wait_class_id
    AND n.wait_class != 'Idle'
`

func (c *Collector) collectWaitClass(ctx context.Context, s *snapshot) error {
	return c.forEachRow(ctx, queryWaitClass, func(r row) error {
		class := r["WAIT_CLASS"]
		value, err := r.number("WAIT_TIME")
		if err != nil {
			return fmt.Errorf("wait class %q: %w", class, err)
		}
		s.waitClasses[class] = math.Trunc(value * precision)
		return nil
	})
}
