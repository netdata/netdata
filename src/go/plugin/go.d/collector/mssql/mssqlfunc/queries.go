// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

// queryDatabaseNamesByID retrieves database_id to name mappings. READPAST leaves out a
// database that is being created or restored: without it the read waits until that ends.
const queryDatabaseNamesByID = `
SELECT database_id, name
FROM sys.databases WITH (READPAST);
`

// queryQueryStoreSupported reports whether this instance exposes Query Store.
// sys.databases.is_query_store_on arrived in SQL Server 2016 (13.x). Probing for the
// column rather than comparing ProductVersion keeps Azure SQL Database working: it
// reports version 12.x yet is newer than SQL Server 2016 and does support Query Store.
const queryQueryStoreSupported = `
SELECT COUNT(*)
FROM sys.all_columns AS c
INNER JOIN sys.all_objects AS o ON o.object_id = c.object_id
WHERE o.name = 'databases'
  AND o.schema_id = SCHEMA_ID('sys')
  AND c.name = 'is_query_store_on';
`

// queryQueryStoreHasWaits reports whether this instance records the waits of queries in Query Store.
const queryQueryStoreHasWaits = `
SELECT COUNT(*)
FROM sys.all_objects
WHERE name = 'query_store_wait_stats'
  AND schema_id = SCHEMA_ID('sys');
`

// queryPlanCacheColumns discovers which sys.dm_exec_query_stats columns this release has.
// The DMV exists since SQL Server 2005 but gained columns over time, so top-queries probes
// it instead of gating on a version number.
const queryPlanCacheColumns = `SELECT TOP 0 * FROM sys.dm_exec_query_stats`
