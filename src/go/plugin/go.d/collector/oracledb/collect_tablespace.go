// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"context"
	"fmt"
	"math"
	"strings"
)

const queryTablespace = `
SELECT 
    ts.tablespace_name,
    ts.contents AS tablespace_type,
    CASE 
        WHEN df_all.files_with_autoextend = 0 THEN 'NO'
        WHEN df_all.files_with_autoextend = df_all.total_files THEN 'YES'
        ELSE 'MIXED (' || df_all.files_with_autoextend || '/' || df_all.total_files || ')'
    END AS autoextend_status,
    CASE 
        -- For PERMANENT tablespaces: allocated - free
        WHEN ts.contents = 'PERMANENT' THEN 
            COALESCE(df_all.allocated_bytes, 0) - COALESCE(fs.free_bytes, 0)
        -- For UNDO tablespaces: undo that new transactions cannot reuse. Expired undo is free to reuse, and
        -- unexpired undo too unless the tablespace guarantees retention.
        WHEN ts.contents = 'UNDO' THEN
            COALESCE(ue.active_bytes, 0)
            + CASE WHEN ts.retention = 'GUARANTEE' THEN COALESCE(ue.unexpired_bytes, 0) ELSE 0 END
        -- For TEMPORARY tablespaces: use v$temp_space_header
        WHEN ts.contents = 'TEMPORARY' THEN 
            COALESCE(tu.used_bytes, 0)
        ELSE 0
    END AS used_bytes,
    COALESCE(df_all.allocated_bytes, 0) AS allocated_bytes,
    -- For max_bytes, only count maxbytes from files with autoextend=YES
    COALESCE(df_all.max_bytes, 0) AS max_bytes
FROM 
    dba_tablespaces ts
    -- Combined datafiles and tempfiles info with autoextend counts
    LEFT JOIN (
        SELECT 
            tablespace_name,
            COUNT(*) AS total_files,
            SUM(CASE WHEN autoextensible = 'YES' THEN 1 ELSE 0 END) AS files_with_autoextend,
            SUM(bytes) AS allocated_bytes,
            -- Only count maxbytes for files with autoextend enabled
            SUM(CASE 
                WHEN autoextensible = 'YES' AND maxbytes > 0 THEN maxbytes
                WHEN autoextensible = 'YES' AND maxbytes = 0 THEN bytes
                ELSE bytes  -- For non-autoextend files, current size is the max
            END) AS max_bytes
        FROM dba_data_files
        GROUP BY tablespace_name
        UNION ALL
        SELECT 
            tablespace_name,
            COUNT(*) AS total_files,
            SUM(CASE WHEN autoextensible = 'YES' THEN 1 ELSE 0 END) AS files_with_autoextend,
            SUM(bytes) AS allocated_bytes,
            SUM(CASE 
                WHEN autoextensible = 'YES' AND maxbytes > 0 THEN maxbytes
                WHEN autoextensible = 'YES' AND maxbytes = 0 THEN bytes
                ELSE bytes
            END) AS max_bytes
        FROM dba_temp_files
        GROUP BY tablespace_name
    ) df_all ON ts.tablespace_name = df_all.tablespace_name
    -- Free space for permanent tablespaces
    LEFT JOIN (
        SELECT 
            tablespace_name,
            SUM(bytes) AS free_bytes
        FROM dba_free_space
        GROUP BY tablespace_name
    ) fs ON ts.tablespace_name = fs.tablespace_name
    -- Undo extents by status for UNDO tablespaces
    LEFT JOIN (
        SELECT
            tablespace_name,
            SUM(CASE WHEN status = 'ACTIVE' THEN bytes ELSE 0 END) AS active_bytes,
            SUM(CASE WHEN status = 'UNEXPIRED' THEN bytes ELSE 0 END) AS unexpired_bytes
        FROM dba_undo_extents
        GROUP BY tablespace_name
    ) ue ON ts.tablespace_name = ue.tablespace_name
    -- Used space for TEMPORARY tablespaces
    LEFT JOIN (
        SELECT 
            tablespace_name,
            SUM(bytes_used) AS used_bytes
        FROM v$temp_space_header
        GROUP BY tablespace_name
    ) tu ON ts.tablespace_name = tu.tablespace_name
WHERE 
    df_all.tablespace_name IS NOT NULL  -- Only show tablespaces with datafiles/tempfiles
ORDER BY 
    ts.tablespace_name
`

func (c *Collector) collectTablespace(ctx context.Context, s *snapshot) error {
	return c.forEachRow(ctx, queryTablespace, func(r row) error {
		name := r["TABLESPACE_NAME"]
		space, err := parseTablespace(r)
		if err != nil {
			return fmt.Errorf("tablespace %q: %w", name, err)
		}
		if r["TABLESPACE_TYPE"] != "TEMPORARY" {
			s.tablespaces[name] = space
		}
		return nil
	})
}

// parseTablespace measures a tablespace against its size limit: the allocated size when none of its files can grow,
// otherwise MAX_BYTES, which counts each file that can grow at its maximum size.
func parseTablespace(r row) (tablespace, error) {
	allocated, err := r.number("ALLOCATED_BYTES")
	if err != nil {
		return tablespace{}, err
	}
	limit, err := r.number("MAX_BYTES")
	if err != nil {
		return tablespace{}, err
	}
	used, err := r.number("USED_BYTES")
	if err != nil {
		return tablespace{}, err
	}

	autoextend := autoextendStatus(r["AUTOEXTEND_STATUS"])
	if autoextend == "disabled" {
		limit = allocated
	}
	used = min(used, limit)
	var utilization float64
	if limit > 0 {
		utilization = math.Trunc(used / limit * 100 * precision)
	}
	return tablespace{
		autoextend:  autoextend,
		used:        used,
		available:   limit - used,
		utilization: utilization,
	}, nil
}

// autoextendStatus names the AUTOEXTEND_STATUS values YES, NO and MIXED (n/m) for the autoextend_status label.
func autoextendStatus(status string) string {
	switch {
	case status == "YES":
		return "enabled"
	case status == "NO":
		return "disabled"
	case strings.HasPrefix(status, "MIXED"):
		return "mixed"
	}
	return status
}
