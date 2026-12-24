// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const timePickerNote = " The time picker does not change this period."

// statsPeriod is the period that the numbers of a statistics view cover, as Top Queries shows it.
type statsPeriod struct {
	choice string // follows the column in a sort choice
	help   string
}

// readStatsPeriod reads the period from the database. When the database does not know it or the read fails, the texts
// describe the period without a date: Top Queries does not fail because of them.
func readStatsPeriod(ctx context.Context, db queryer, view statsView) statsPeriod {
	if view.name == extPgStatMonitor {
		return retainedBucketsPeriod(readRetainedBuckets(ctx, db))
	}
	return sinceResetPeriod(readLastReset(ctx, db, view))
}

// readLastReset returns when all the statistics of pg_stat_statements were last reset, or the zero time.
func readLastReset(ctx context.Context, db queryer, view statsView) time.Time {
	if !view.hasInfo {
		return time.Time{}
	}
	var reset sql.NullTime
	query := "SELECT stats_reset FROM " + pgx.Identifier{view.schema, statsInfoView}.Sanitize()
	if err := db.QueryRowContext(ctx, query).Scan(&reset); err != nil {
		return time.Time{}
	}
	return reset.Time
}

func sinceResetPeriod(reset time.Time) statsPeriod {
	if reset.IsZero() {
		return statsPeriod{
			choice: "since last reset",
			help: "The statements that cost the most since the statistics were last reset, from pg_stat_statements." +
				timePickerNote,
		}
	}
	reset = reset.UTC()
	return statsPeriod{
		choice: "since " + reset.Format(time.DateOnly),
		help: fmt.Sprintf("The statements that cost the most since %s UTC, when the statistics were last reset, "+
			"from pg_stat_statements.", reset.Format("2006-01-02 15:04")) + timePickerNote,
	}
}

// readRetainedBuckets returns how far back the time buckets of the pg_stat_monitor view go, or zero. The view leaves
// out the buckets that started earlier. Both settings change only with a server restart.
func readRetainedBuckets(ctx context.Context, db queryer) time.Duration {
	const query = `
SELECT buckets.setting::pg_catalog.int8 OPERATOR(pg_catalog.*) seconds.setting::pg_catalog.int8
FROM pg_catalog.pg_settings buckets, pg_catalog.pg_settings seconds
WHERE buckets.name OPERATOR(pg_catalog.=) 'pg_stat_monitor.pgsm_max_buckets'
AND seconds.name OPERATOR(pg_catalog.=) 'pg_stat_monitor.pgsm_bucket_time'`

	var seconds int64
	if err := db.QueryRowContext(ctx, query).Scan(&seconds); err != nil {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

func retainedBucketsPeriod(retained time.Duration) statsPeriod {
	if retained <= 0 {
		return statsPeriod{
			help: "The statements that cost the most in the time buckets that pg_stat_monitor keeps." + timePickerNote,
		}
	}
	last := "last " + wholeUnits(retained)
	return statsPeriod{
		choice: last,
		help:   "The statements that cost the most in the " + last + ", from pg_stat_monitor." + timePickerNote,
	}
}

// wholeUnits formats a duration in the largest unit that divides it, such as "10 minutes" or "90 seconds".
func wholeUnits(d time.Duration) string {
	unit, name := time.Second, "second"
	switch {
	case d%time.Hour == 0:
		unit, name = time.Hour, "hour"
	case d%time.Minute == 0:
		unit, name = time.Minute, "minute"
	}
	if d == unit {
		return name
	}
	return fmt.Sprintf("%d %ss", d/unit, name)
}
