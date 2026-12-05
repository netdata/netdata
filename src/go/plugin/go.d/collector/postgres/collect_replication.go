// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"fmt"
)

func (c *Collector) collectReplication() error {
	if err := c.collectStandbyAppWALDelta(); err != nil {
		return fmt.Errorf("querying replication standby app wal delta error: %v", err)
	}

	if c.server.version >= pgVersion10 {
		if err := c.collectStandbyAppWALLag(); err != nil {
			return fmt.Errorf("querying replication standby app wal lag error: %v", err)
		}
	}

	if c.server.version >= pgVersion10 && c.canQueryReplicationSlotFiles() {
		if err := c.collectReplicationSlotFiles(); err != nil {
			return fmt.Errorf("querying replication slot files error: %v", err)
		}
	}

	return nil
}

func (c *Collector) collectStandbyAppWALDelta() error {
	q := queryReplicationStandbyAppDelta(c.server.version)

	var app string
	return c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "application_name":
			app = value
			c.getReplAppMetrics(app).updated = true
		default:
			// TODO: delta calculation was changed in https://github.com/netdata/netdata/go/plugins/plugin/go.d/pull/1039
			// - 'replay_delta' (probably other deltas too?) can be negative
			// - Also, WAL delta != WAL lag after that PR
			v := max(parseInt(value), 0)
			switch column {
			case "sent_delta":
				c.getReplAppMetrics(app).walSentDelta += v
			case "write_delta":
				c.getReplAppMetrics(app).walWriteDelta += v
			case "flush_delta":
				c.getReplAppMetrics(app).walFlushDelta += v
			case "replay_delta":
				c.getReplAppMetrics(app).walReplayDelta += v
			}
		}
	})
}

func (c *Collector) collectStandbyAppWALLag() error {
	q := queryReplicationStandbyAppLag()

	var app string
	return c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "application_name":
			app = value
			c.getReplAppMetrics(app).updated = true
		case "write_lag":
			c.getReplAppMetrics(app).walWriteLag += parseInt(value)
		case "flush_lag":
			c.getReplAppMetrics(app).walFlushLag += parseInt(value)
		case "replay_lag":
			c.getReplAppMetrics(app).walReplayLag += parseInt(value)
		}
	})
}

func (c *Collector) collectReplicationSlotFiles() error {
	q := queryReplicationSlotFiles(c.server.version)

	var slot string
	return c.queryRows(q, func(column, value string, _ bool) {
		switch column {
		case "slot_name":
			slot = value
			c.getReplSlotMetrics(slot).updated = true
		case "replslot_wal_keep":
			c.getReplSlotMetrics(slot).walKeep += parseInt(value)
		case "replslot_files":
			c.getReplSlotMetrics(slot).files += parseInt(value)
		}
	})
}

func (c *Collector) getReplAppMetrics(name string) *replStandbyAppMetrics {
	app, ok := c.mx.replApps[name]
	if !ok {
		app = &replStandbyAppMetrics{name: name}
		c.mx.replApps[name] = app
	}
	return app
}

func (c *Collector) getReplSlotMetrics(name string) *replSlotMetrics {
	slot, ok := c.mx.replSlots[name]
	if !ok {
		slot = &replSlotMetrics{name: name}
		c.mx.replSlots[name] = slot
	}
	return slot
}

func queryReplicationStandbyAppDelta(version int) string {
	if version < pgVersion10 {
		return `
SELECT application_name,
       pg_xlog_location_diff(
               CASE pg_is_in_recovery()
                   WHEN true THEN pg_last_xlog_receive_location()
                   ELSE pg_current_xlog_location()
                   END,
               sent_location)   AS sent_delta,
       pg_xlog_location_diff(
               sent_location, write_location)  AS write_delta,
       pg_xlog_location_diff(
               write_location, flush_location)  AS flush_delta,
       pg_xlog_location_diff(
               flush_location, replay_location) AS replay_delta
FROM pg_stat_replication psr
WHERE application_name IS NOT NULL;
`
	}
	return `
SELECT application_name,
       pg_wal_lsn_diff(
               CASE pg_is_in_recovery()
                   WHEN true THEN pg_last_wal_receive_lsn()
                   ELSE pg_current_wal_lsn()
                   END,
               sent_lsn)   AS sent_delta,
       pg_wal_lsn_diff(
               sent_lsn, write_lsn)  AS write_delta,
       pg_wal_lsn_diff(
               write_lsn, flush_lsn)  AS flush_delta,
       pg_wal_lsn_diff(
               flush_lsn, replay_lsn) AS replay_delta
FROM pg_stat_replication
WHERE application_name IS NOT NULL;
`
}

func queryReplicationStandbyAppLag() string {
	return `
SELECT application_name,
       COALESCE(EXTRACT(EPOCH FROM write_lag)::bigint, 0)  AS write_lag,
       COALESCE(EXTRACT(EPOCH FROM flush_lag)::bigint, 0)  AS flush_lag,
       COALESCE(EXTRACT(EPOCH FROM replay_lag)::bigint, 0) AS replay_lag
FROM pg_stat_replication psr
WHERE application_name IS NOT NULL;
`
}

func queryReplicationSlotFiles(version int) string {
	if version < pgVersion11 {
		return `
WITH wal_size AS (
  SELECT
    current_setting('wal_block_size')::INT * setting::INT AS val
  FROM pg_settings
  WHERE name = 'wal_segment_size'
  )
SELECT
    slot_name,
    slot_type,
    replslot_wal_keep,
    count(slot_file) AS replslot_files
FROM
    (SELECT
        slot.slot_name,
        CASE
            WHEN slot_file <> 'state' THEN 1
        END AS slot_file ,
        slot_type,
        COALESCE (
          floor(
            CASE WHEN pg_is_in_recovery()
            THEN (
              pg_wal_lsn_diff(pg_last_wal_receive_lsn(), slot.restart_lsn)
              -- this is needed to account for whole WAL retention and
              -- not only size retention
              + (pg_wal_lsn_diff(restart_lsn, '0/0') % s.val)
            ) / s.val
            ELSE (
              pg_wal_lsn_diff(pg_current_wal_lsn(), slot.restart_lsn)
              -- this is needed to account for whole WAL retention and
              -- not only size retention
              + (pg_walfile_name_offset(restart_lsn)).file_offset
            ) / s.val
            END
          ),0) AS replslot_wal_keep
    FROM pg_replication_slots slot
    LEFT JOIN (
        SELECT
            slot2.slot_name,
            pg_ls_dir('pg_replslot/' || slot2.slot_name) AS slot_file
        FROM pg_replication_slots slot2
        ) files (slot_name, slot_file)
        ON slot.slot_name = files.slot_name
    CROSS JOIN wal_size s
    ) AS d
GROUP BY
    slot_name,
    slot_type,
    replslot_wal_keep;
`
	}

	return `
WITH wal_size AS (
  SELECT
    setting::int AS val
  FROM pg_settings
  WHERE name = 'wal_segment_size'
  )
SELECT
    slot_name,
    slot_type,
    replslot_wal_keep,
    count(slot_file) AS replslot_files
FROM
    (SELECT
        slot.slot_name,
        CASE
            WHEN slot_file <> 'state' THEN 1
        END AS slot_file ,
        slot_type,
        COALESCE (
          floor(
            CASE WHEN pg_is_in_recovery()
            THEN (
              pg_wal_lsn_diff(pg_last_wal_receive_lsn(), slot.restart_lsn)
              -- this is needed to account for whole WAL retention and
              -- not only size retention
              + (pg_wal_lsn_diff(restart_lsn, '0/0') % s.val)
            ) / s.val
            ELSE (
              pg_wal_lsn_diff(pg_current_wal_lsn(), slot.restart_lsn)
              -- this is needed to account for whole WAL retention and
              -- not only size retention
              + (pg_walfile_name_offset(restart_lsn)).file_offset
            ) / s.val
            END
          ),0) AS replslot_wal_keep
    FROM pg_replication_slots slot
    LEFT JOIN (
        SELECT
            slot2.slot_name,
            pg_ls_dir('pg_replslot/' || slot2.slot_name) AS slot_file
        FROM pg_replication_slots slot2
        ) files (slot_name, slot_file)
        ON slot.slot_name = files.slot_name
    CROSS JOIN wal_size s
    ) AS d
GROUP BY
    slot_name,
    slot_type,
    replslot_wal_keep;
`
}
